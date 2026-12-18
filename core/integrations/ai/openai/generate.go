// file: core/integrations/ai/openai/generate.go
// guid: c6d1f8a4-3e29-4b57-a0c3-5d8e2b7f9a14

package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	oai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// ---- text --------------------------------------------------------------------------

// chatParams turns a text request into the SDK's chat completion params.
func chatParams(model string, req ai.TextRequest) (oai.ChatCompletionNewParams, error) {
	msgs := make([]oai.ChatCompletionMessageParamUnion, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, oai.SystemMessage(req.System))
	}
	for _, m := range req.Messages {
		switch m.Role {
		case ai.RoleSystem:
			msgs = append(msgs, oai.SystemMessage(joinText(m.Parts)))
		case ai.RoleAssistant:
			msgs = append(msgs, oai.AssistantMessage(joinText(m.Parts)))
		case ai.RoleUser:
			user, err := userMessage(m.Parts)
			if err != nil {
				return oai.ChatCompletionNewParams{}, err
			}
			msgs = append(msgs, user)
		default:
			return oai.ChatCompletionNewParams{}, fmt.Errorf("unknown message role %q", string(m.Role))
		}
	}
	p := oai.ChatCompletionNewParams{Model: shared.ChatModel(model), Messages: msgs}
	if req.MaxOutputTokens > 0 {
		p.MaxCompletionTokens = param.NewOpt(int64(req.MaxOutputTokens))
	}
	if req.Temperature != nil {
		p.Temperature = param.NewOpt(*req.Temperature)
	}
	if req.Seed != nil {
		p.Seed = param.NewOpt(*req.Seed)
	}
	if len(req.Stop) > 0 {
		p.Stop = oai.ChatCompletionNewParamsStopUnion{OfStringArray: req.Stop}
	}
	if req.PromptCacheKey != "" {
		p.PromptCacheKey = param.NewOpt(req.PromptCacheKey)
	}
	if req.User != "" {
		p.User = param.NewOpt(req.User)
	}
	switch req.Output.Kind {
	case ai.OutputJSONObject:
		f := shared.NewResponseFormatJSONObjectParam()
		p.ResponseFormat = oai.ChatCompletionNewParamsResponseFormatUnion{OfJSONObject: &f}
	case ai.OutputJSONSchema:
		if len(req.Output.Schema) == 0 {
			return oai.ChatCompletionNewParams{}, fmt.Errorf("a JSON Schema output needs its schema")
		}
		js := shared.ResponseFormatJSONSchemaJSONSchemaParam{Name: req.Output.Name, Schema: req.Output.Schema}
		if req.Output.Strict {
			js.Strict = param.NewOpt(true)
		}
		p.ResponseFormat = oai.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{JSONSchema: js},
		}
	}
	return p, nil
}

func joinText(parts []ai.Part) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// userMessage is a user turn: plain text when it has no image, content parts
// when it has (vision).
func userMessage(parts []ai.Part) (oai.ChatCompletionMessageParamUnion, error) {
	hasImage := false
	for _, p := range parts {
		if p.Image != nil {
			hasImage = true
		}
	}
	if !hasImage {
		return oai.UserMessage(joinText(parts)), nil
	}
	var out []oai.ChatCompletionContentPartUnionParam
	for _, p := range parts {
		switch {
		case p.Image != nil:
			if p.Image.MIME == "" || len(p.Image.Data) == 0 {
				return oai.ChatCompletionMessageParamUnion{}, fmt.Errorf("an image part needs a MIME type and data")
			}
			url := "data:" + p.Image.MIME + ";base64," + base64.StdEncoding.EncodeToString(p.Image.Data)
			out = append(out, oai.ImageContentPart(oai.ChatCompletionContentPartImageImageURLParam{URL: url}))
		case p.Text != "":
			out = append(out, oai.TextContentPart(p.Text))
		}
	}
	return oai.UserMessage(out), nil
}

// usageOf reads a completion's usage.
func usageOf(u oai.CompletionUsage) ai.Usage {
	return ai.Usage{Requests: 1, InputTokens: u.PromptTokens, CachedInputTokens: u.PromptTokensDetails.CachedTokens, OutputTokens: u.CompletionTokens}
}

// Generate runs one chat completion.
func (i *instance) Generate(ctx context.Context, model string, req ai.TextRequest) (ai.TextResponse, error) {
	p, err := chatParams(model, req)
	if err != nil {
		return ai.TextResponse{}, &integrations.Error{Ref: i.ref, Op: "generate", Class: integrations.ClassInvalid, Err: err}
	}
	comp, err := i.cl.Chat.Completions.New(ctx, p)
	if err != nil {
		return ai.TextResponse{}, i.fail(ctx, "generate", err)
	}
	if len(comp.Choices) == 0 {
		return ai.TextResponse{}, i.badOutput("generate", "the server returned no choices")
	}
	ch := comp.Choices[0]
	if ch.Message.Refusal != "" {
		return ai.TextResponse{}, i.badOutput("generate", "the model refused the request")
	}
	return ai.TextResponse{Text: ch.Message.Content, FinishReason: string(ch.FinishReason), Model: comp.Model, Usage: usageOf(comp.Usage)}, nil
}

// ---- embeddings -----------------------------------------------------------------------

// Embed runs one embeddings call. A reply with a different number of vectors
// than inputs is unusable, never padded or truncated.
func (i *instance) Embed(ctx context.Context, model string, req ai.EmbedRequest) (ai.EmbedResponse, error) {
	resp, err := i.cl.Embeddings.New(ctx, embedParams(model, req))
	if err != nil {
		return ai.EmbedResponse{}, i.fail(ctx, "embed", err)
	}
	if len(resp.Data) != len(req.Inputs) {
		return ai.EmbedResponse{}, i.badOutput("embed", fmt.Sprintf("the server returned %d vectors for %d inputs", len(resp.Data), len(req.Inputs)))
	}
	vecs, ok := vectorsOf(resp.Data)
	if !ok {
		return ai.EmbedResponse{}, i.badOutput("embed", "the server returned vectors with a bad index")
	}
	return ai.EmbedResponse{Vectors: vecs, Model: resp.Model,
		Usage: ai.Usage{Requests: 1, InputTokens: resp.Usage.PromptTokens}}, nil
}

// embedParams is req as an embeddings request body, for a call and for a
// batch line alike.
func embedParams(model string, req ai.EmbedRequest) oai.EmbeddingNewParams {
	p := oai.EmbeddingNewParams{
		Input: oai.EmbeddingNewParamsInputUnion{OfArrayOfStrings: req.Inputs},
		Model: oai.EmbeddingModel(model),
	}
	if req.Dimensions > 0 {
		p.Dimensions = param.NewOpt(int64(req.Dimensions))
	}
	if req.User != "" {
		p.User = param.NewOpt(req.User)
	}
	return p
}

// vectorsOf orders the returned embeddings by their index. It reports false
// when an index is out of range or repeated, so the reply is unusable: never
// padded, never reordered by guesswork.
func vectorsOf(data []oai.Embedding) ([][]float32, bool) {
	vecs := make([][]float32, len(data))
	for _, d := range data {
		if d.Index < 0 || int(d.Index) >= len(vecs) || vecs[d.Index] != nil {
			return nil, false
		}
		v := make([]float32, len(d.Embedding))
		for j, f := range d.Embedding {
			v[j] = float32(f)
		}
		vecs[d.Index] = v
	}
	return vecs, true
}

// ---- transcription ----------------------------------------------------------------------

// defaultTranscribeModel is asked for when the endpoint names none.
const defaultTranscribeModel = "whisper-1"

// audioUpload gives the upload a file name whose extension carries the format
// (the server identifies the audio by it) and the content type to send with it.
// A MIME type the adapter does not know, or none, is uploaded as mp3: the
// extension is what the server reads, and the content type must still be a
// valid media type, because the SDK refuses to encode the upload without one.
func audioUpload(mimeType string) (name, contentType string) {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "audio.wav", "audio/wav"
	case "audio/flac", "audio/x-flac":
		return "audio.flac", "audio/flac"
	case "audio/ogg", "audio/opus":
		return "audio.ogg", "audio/ogg"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return "audio.m4a", "audio/mp4"
	case "audio/webm":
		return "audio.webm", "audio/webm"
	}
	return "audio.mp3", "audio/mpeg"
}

// transcription is the verbose_json reply, read from the raw body so the
// adapter does not depend on the SDK's response union.
type transcription struct {
	Text     string  `json:"text"`
	Language string  `json:"language"`
	Duration float64 `json:"duration"`
	Segments []struct {
		Start float64 `json:"start"`
		End   float64 `json:"end"`
		Text  string  `json:"text"`
	} `json:"segments"`
}

// Transcribe uploads the audio and returns the transcript. A library path is
// not readable here: the adapter has no access to the library, so a request
// that carries only a path belongs to an endpoint with shared-filesystem access
// (a different adapter), and is refused as unsupported.
func (i *instance) Transcribe(ctx context.Context, model string, req ai.TranscribeRequest) (ai.TranscribeResponse, error) {
	if len(req.Audio.Data) == 0 {
		return ai.TranscribeResponse{}, &integrations.Error{Ref: i.ref, Op: "transcribe", Class: integrations.ClassUnsupported,
			Err: fmt.Errorf("this adapter uploads audio bytes; it cannot read a library path")}
	}
	if model == "" {
		model = defaultTranscribeModel
	}
	name, contentType := audioUpload(req.Audio.MIME)
	p := oai.AudioTranscriptionNewParams{
		File:           oai.File(bytes.NewReader(req.Audio.Data), name, contentType),
		Model:          oai.AudioModel(model),
		ResponseFormat: oai.AudioResponseFormatVerboseJSON,
	}
	if req.Language != "" {
		p.Language = param.NewOpt(req.Language)
	}
	if req.Prompt != "" {
		p.Prompt = param.NewOpt(req.Prompt)
	}
	if req.Timestamps {
		p.TimestampGranularities = []string{"segment"}
	}
	resp, err := i.cl.Audio.Transcriptions.New(ctx, p)
	if err != nil {
		return ai.TranscribeResponse{}, i.fail(ctx, "transcribe", err)
	}
	var t transcription
	if err := json.Unmarshal([]byte(resp.RawJSON()), &t); err != nil {
		return ai.TranscribeResponse{}, i.badOutput("transcribe", "the server's transcript is not JSON")
	}
	out := ai.TranscribeResponse{Text: t.Text, Language: t.Language, Duration: seconds(t.Duration)}
	for _, s := range t.Segments {
		out.Segments = append(out.Segments, ai.Segment{Start: seconds(s.Start), End: seconds(s.End), Text: s.Text})
	}
	out.Usage = ai.Usage{Requests: 1, AudioSeconds: t.Duration}
	return out, nil
}

func seconds(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// drain reads at most 1 MiB of a response body and closes it, so a short
// leftover does not cost the pooled connection. The call it follows is already
// decided and neither step can change that, so a failure is logged at debug: a
// body that cannot be read to its end is closed unread, which drops the
// connection and is all a failed drain needs.
func drain(log *slog.Logger, rc io.ReadCloser) {
	if rc == nil {
		return
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(rc, 1<<20)); err != nil {
		log.Debug("openai: drain a response body", "err", err)
	}
	if err := rc.Close(); err != nil {
		log.Debug("openai: close a response body", "err", err)
	}
}

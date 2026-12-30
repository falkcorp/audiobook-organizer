// file: internal/server/mcp/whoami.go
// guid: c42eea4e-bdc8-454c-a934-703aca1b4a3f

package mcp

type whoamiIn struct{}

type whoamiOut struct {
	Name     string   `json:"name" jsonschema:"the person you act as"`
	Via      string   `json:"signed_in_with"`
	On       []Group  `json:"groups_on" jsonschema:"kinds of tools this person allows AI apps to use"`
	Off      []Group  `json:"groups_off" jsonschema:"kinds of tools switched off for AI apps"`
	Tools    []string `json:"tools"`
	Missing  []string `json:"tools_not_offered,omitempty" jsonschema:"each with the reason"`
	SeeFiles bool     `json:"sees_file_paths"`
}

func whoami() Tool {
	return define(Tool{
		Name: "whoami", Title: "Who am I", Group: GroupRead, ReadOnly: true,
		Description: "Who you are acting as in this library and which tools they allow. Use it when a tool is missing or refused.",
	}, func(c *Call, _ whoamiIn) (whoamiOut, error) {
		out := whoamiOut{Name: c.Name, Via: c.Via, On: []Group{}, Off: []Group{}, SeeFiles: c.seesPaths()}
		for _, g := range Groups {
			if c.on[g] {
				out.On = append(out.On, g)
			} else {
				out.Off = append(out.Off, g)
			}
		}
		for _, t := range registry() {
			if why := c.lacks(t); why != "" {
				out.Missing = append(out.Missing, t.Name+": "+why)
			} else {
				out.Tools = append(out.Tools, t.Name)
			}
		}
		return out, nil
	})
}

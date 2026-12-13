// file: web/src/components/settings/AIBackendsSection.test.tsx
// guid: 3c4d5e6f-7a8b-9c0d-1e2f-3a4b5c6d7e8f

import { render, screen, fireEvent, waitFor, within } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { AIBackendsSection } from './AIBackendsSection';
import * as api from '../../services/api';
import * as integrations from '../../services/coreIntegrations';
import type { IntegrationInstance } from '../../services/coreIntegrations';

vi.mock('../../services/api', async () => {
  const actual = await vi.importActual<typeof api>('../../services/api');
  return { ...actual, getAIBackendsStatus: vi.fn(), pullAIBackendModel: vi.fn() };
});
vi.mock('../../services/coreIntegrations', async () => {
  const actual = await vi.importActual<typeof integrations>('../../services/coreIntegrations');
  return { ...actual, listInstances: vi.fn(), putInstance: vi.fn() };
});

const ollama: IntegrationInstance = {
  kind: 'ai',
  id: 'ollama',
  adapter: 'core.openai_compat',
  name: 'Ollama',
  enabled: false,
  priority: 10,
  origin: 'stored',
  local: true,
  settings: { url: 'http://box:11434/v1', text_model: 'qwen2.5:7b', embed_model: 'bge-m3' },
  secrets_set: {},
  limits: {},
  version: 2,
  stored: true,
};

describe('AIBackendsSection', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(integrations.listInstances).mockResolvedValue([ollama]);
  });

  it('shows loading, then each ai instance with its URL and models', async () => {
    render(<AIBackendsSection />);
    expect(screen.getByTestId('ai-backends-loading')).toBeInTheDocument();
    const card = await screen.findByTestId('ai-backend-ollama');
    expect(within(card).getByLabelText('Base URL')).toHaveValue('http://box:11434/v1');
    expect(within(card).getByLabelText('LLM model')).toHaveValue('qwen2.5:7b');
    expect(integrations.listInstances).toHaveBeenCalledTimes(1);
  });

  it('shows the empty state when no instance exists', async () => {
    vi.mocked(integrations.listInstances).mockResolvedValue([]);
    render(<AIBackendsSection />);
    expect(await screen.findByTestId('ai-backends-empty')).toBeInTheDocument();
  });

  it('shows the load error, not the empty state', async () => {
    vi.mocked(integrations.listInstances).mockRejectedValue(new Error('403 forbidden'));
    render(<AIBackendsSection />);
    expect(await screen.findByTestId('ai-backends-load-error')).toHaveTextContent('403 forbidden');
    expect(screen.queryByTestId('ai-backends-empty')).not.toBeInTheDocument();
  });

  it('enabling an instance PUTs it with enabled true', async () => {
    vi.mocked(integrations.putInstance).mockResolvedValue({ ...ollama, enabled: true, version: 3 });
    render(<AIBackendsSection />);
    fireEvent.click(await screen.findByLabelText('Enable Ollama'));
    await waitFor(() =>
      expect(integrations.putInstance).toHaveBeenCalledWith(ollama, { enabled: true })
    );
  });

  it('saving an edited model PUTs the new settings', async () => {
    vi.mocked(integrations.putInstance).mockImplementation(async (inst) => ({
      ...inst,
      version: 3,
    }));
    render(<AIBackendsSection />);
    const card = await screen.findByTestId('ai-backend-ollama');
    fireEvent.change(within(card).getByLabelText('Embedding model'), {
      target: { value: 'nomic' },
    });
    fireEvent.click(within(card).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(integrations.putInstance).toHaveBeenCalledTimes(1));
    const [sent] = vi.mocked(integrations.putInstance).mock.calls[0]!;
    expect(sent.settings).toEqual({
      url: 'http://box:11434/v1',
      text_model: 'qwen2.5:7b',
      embed_model: 'nomic',
    });
  });

  it('shows a save refusal', async () => {
    vi.mocked(integrations.putInstance).mockRejectedValue(new Error('needs an interactive admin'));
    render(<AIBackendsSection />);
    fireEvent.click(await screen.findByLabelText('Enable Ollama'));
    expect(await screen.findByText(/needs an interactive admin/)).toBeInTheDocument();
  });

  it('Test Connection renders each probed backend and offers a pull for a missing model', async () => {
    vi.mocked(api.getAIBackendsStatus).mockResolvedValue({
      backends: [
        {
          ref: 'ai/ollama',
          name: 'Ollama',
          url: 'http://box:11434/v1',
          reachable: true,
          embedding_model: { name: 'bge-m3', pulled: false },
          llm_model: { name: 'qwen2.5:7b', pulled: true },
        },
      ],
    });
    vi.mocked(api.pullAIBackendModel).mockResolvedValue({ model: 'bge-m3', pulled: true });
    render(<AIBackendsSection />);
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));
    const box = await screen.findByTestId('ai-backends-status');
    expect(within(box).getByText('Reachable')).toBeInTheDocument();
    fireEvent.click(within(box).getByRole('button', { name: 'Pull now' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(api.pullAIBackendModel).toHaveBeenCalledWith('bge-m3'));
  });

  it('Test Connection with no local backend says so', async () => {
    vi.mocked(api.getAIBackendsStatus).mockResolvedValue({ backends: [] });
    render(<AIBackendsSection />);
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));
    expect(await screen.findByText('No enabled local backend to check.')).toBeInTheDocument();
  });

  it('shows the status error', async () => {
    vi.mocked(api.getAIBackendsStatus).mockRejectedValue(new Error('router unavailable'));
    render(<AIBackendsSection />);
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }));
    expect(await screen.findByText('router unavailable')).toBeInTheDocument();
  });
});

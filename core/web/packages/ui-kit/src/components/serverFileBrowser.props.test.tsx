// file: core/web/packages/ui-kit/src/components/serverFileBrowser.props.test.tsx
// guid: 8a059355-07a4-4f0f-8d54-62940f8c60a9

import '@testing-library/jest-dom/vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ServerFileBrowser, type BrowseResult } from './ServerFileBrowser';

const LISTING: BrowseResult = {
  path: '/wayne',
  count: 3,
  items: [
    { name: 'cave', path: '/wayne/cave', is_dir: true, excluded: false },
    { name: 'attic', path: '/wayne/attic', is_dir: true, excluded: true },
    { name: 'ledger.txt', path: '/wayne/ledger.txt', is_dir: false, size: 2048 },
  ],
  disk_info: { exists: true, readable: true, writable: false, total_bytes: 2048, free_bytes: 1024 },
};

function browseOf(result: BrowseResult = LISTING) {
  return vi.fn(async (path: string) => ({ ...result, path: result.path || path }));
}

async function ready() {
  await screen.findByText('cave');
}

const rightClick = (name: string) =>
  fireEvent.contextMenu(screen.getByText(name), { button: 2, clientX: 10, clientY: 10 });
const menuLabels = () => screen.getAllByRole('menuitem').map((i) => i.textContent);

afterEach(() => vi.unstubAllGlobals());

describe('ServerFileBrowser props', () => {
  it('lists what browse returns, folders first, and asks for the initial path', async () => {
    const browse = browseOf();
    render(<ServerFileBrowser browse={browse} initialPath="/wayne" />);
    await ready();
    expect(browse).toHaveBeenCalledWith('/wayne');
    const names = screen.getAllByRole('button').map((b) => b.textContent ?? '');
    expect(names.findIndex((t) => t.startsWith('cave'))).toBeLessThan(names.findIndex((t) => t.startsWith('ledger.txt')));
    expect(screen.getByText('Readable')).toBeInTheDocument();
  });

  it('with browse alone, a folder offers Open and Copy path but no scan action or new tab', async () => {
    render(<ServerFileBrowser browse={browseOf()} />);
    await ready();
    rightClick('cave');
    expect(menuLabels()).toEqual(['Open folder', 'Copy path']);
  });

  it('Open folder in the menu enters the folder', async () => {
    const browse = vi.fn(async (path: string) => (path === '/wayne' ? LISTING : { path, items: [] }));
    render(<ServerFileBrowser browse={browse} initialPath="/wayne" />);
    await ready();
    rightClick('cave');
    fireEvent.click(screen.getByRole('menuitem', { name: 'Open folder' }));
    await waitFor(() => expect(browse).toHaveBeenLastCalledWith('/wayne/cave'));
  });

  it('with folderHref, a folder offers Open in new tab at that address', async () => {
    render(
      <MemoryRouter>
        <ServerFileBrowser browse={browseOf()} folderHref={(p) => `/files?path=${encodeURIComponent(p)}`} />
      </MemoryRouter>
    );
    await ready();
    rightClick('cave');
    const item = screen.getByRole('menuitem', { name: 'Open in new tab' });
    expect(item).toHaveAttribute('href', '/files?path=%2Fwayne%2Fcave');
    expect(item).toHaveAttribute('target', '_blank');
  });

  it('copies a path, and says so when the browser refuses', async () => {
    const writeText = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error('no'));
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { clipboard: { writeText } }));
    render(<ServerFileBrowser browse={browseOf()} />);
    await ready();
    rightClick('ledger.txt');
    fireEvent.click(screen.getByRole('menuitem', { name: 'Copy path' }));
    expect(await screen.findByText('Copied the path.')).toBeInTheDocument();
    expect(writeText).toHaveBeenCalledWith('/wayne/ledger.txt');
    rightClick('ledger.txt');
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Copy path' }));
    expect(await screen.findByText('Could not copy the path.')).toBeInTheDocument();
  });

  it('Shift+right-click keeps the browser menu', async () => {
    render(<ServerFileBrowser browse={browseOf()} />);
    await ready();
    expect(fireEvent.contextMenu(screen.getByText('cave'), { button: 2, shiftKey: true })).toBe(true);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('with include and exclude, offers Exclude on a live folder and calls exclude, then reloads', async () => {
    const browse = browseOf();
    const exclude = vi.fn(async () => ({}));
    const include = vi.fn(async () => {});
    render(<ServerFileBrowser browse={browse} include={include} exclude={exclude} initialPath="/wayne" />);
    await ready();
    rightClick('cave');
    fireEvent.click(await screen.findByText('Exclude from scan'));
    await waitFor(() => expect(exclude).toHaveBeenCalledWith('/wayne/cave'));
    expect(include).not.toHaveBeenCalled();
    await screen.findByText('Folder excluded from scan.');
    expect(browse).toHaveBeenCalledTimes(2);
  });

  it('offers Include on an excluded folder and calls include', async () => {
    const exclude = vi.fn(async () => ({}));
    const include = vi.fn(async () => {});
    render(<ServerFileBrowser browse={browseOf()} include={include} exclude={exclude} initialPath="/wayne" />);
    await ready();
    rightClick('attic');
    fireEvent.click(await screen.findByText('Include in scan'));
    await waitFor(() => expect(include).toHaveBeenCalledWith('/wayne/attic'));
    expect(exclude).not.toHaveBeenCalled();
    await screen.findByText('Folder included in scan.');
  });

  it('offers only the scan action the host supplied, and never to open an excluded folder', async () => {
    render(<ServerFileBrowser browse={browseOf()} exclude={vi.fn(async () => ({}))} />);
    await ready();
    rightClick('attic');
    expect(menuLabels()).toEqual(['Copy path']);
  });

  it('offers a file only Copy path', async () => {
    render(<ServerFileBrowser browse={browseOf()} include={vi.fn()} exclude={vi.fn()} />);
    await ready();
    rightClick('ledger.txt');
    expect(menuLabels()).toEqual(['Copy path']);
  });

  it('shows the failure and keeps going when exclude rejects', async () => {
    const exclude = vi.fn(async () => {
      throw new Error('Arkham says no');
    });
    render(<ServerFileBrowser browse={browseOf()} include={vi.fn()} exclude={exclude} />);
    await ready();
    rightClick('cave');
    fireEvent.click(await screen.findByText('Exclude from scan'));
    expect((await screen.findAllByText('Arkham says no')).length).toBeGreaterThan(0);
  });

  it('shows the error when browse rejects', async () => {
    const browse = vi.fn(async () => {
      throw new Error('vault sealed');
    });
    const log = vi.spyOn(console, 'error').mockImplementation(() => {});
    render(<ServerFileBrowser browse={browse} />);
    expect(await screen.findByText('vault sealed')).toBeInTheDocument();
    log.mockRestore();
  });

  it('reports the listed folder through onSelect once, and does not reload when the parent re-renders with a new onSelect or browse', async () => {
    const browse = browseOf();
    const first = vi.fn();
    const { rerender } = render(<ServerFileBrowser browse={browse} onSelect={first} initialPath="/wayne" />);
    await ready();
    expect(first).toHaveBeenCalledWith('/wayne', true);
    const second = vi.fn();
    rerender(<ServerFileBrowser browse={browse} onSelect={second} initialPath="/wayne" />);
    const inlineBrowse = browseOf();
    rerender(<ServerFileBrowser browse={inlineBrowse} onSelect={vi.fn()} initialPath="/wayne" />);
    await new Promise((r) => setTimeout(r, 20));
    expect(browse).toHaveBeenCalledTimes(1);
    expect(inlineBrowse).not.toHaveBeenCalled();
    expect(first).toHaveBeenCalledTimes(1);
    expect(second).not.toHaveBeenCalled();
  });

  it('enters a folder on click, browsing its path', async () => {
    const browse = vi.fn(async (path: string) => (path === '/wayne' ? LISTING : { path, items: [] }));
    render(<ServerFileBrowser browse={browse} initialPath="/wayne" />);
    await ready();
    fireEvent.click(screen.getByText('cave'));
    await waitFor(() => expect(browse).toHaveBeenLastCalledWith('/wayne/cave'));
  });
});

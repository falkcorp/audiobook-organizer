// file: core/web/packages/ui-kit/src/components/contextMenu/useContextMenu.test.ts
// guid: 173c0409-afd8-45ff-b454-a234e8f045c8

import { describe, expect, it } from 'vitest';
import { keepNativeMenu, menuPosition } from './useContextMenu';

describe('menuPosition', () => {
  const el = document.createElement('div');
  el.getBoundingClientRect = () => ({
    top: 200,
    left: 50,
    height: 40,
    width: 300,
    bottom: 240,
    right: 350,
    x: 50,
    y: 200,
    toJSON: () => ({}),
  });

  it('uses the pointer for a mouse right-click', () => {
    expect(menuPosition({ button: 2, clientX: 10, clientY: 20, currentTarget: el })).toEqual({
      top: 20,
      left: 10,
    });
  });

  it('anchors to the row when the keyboard opened it (menu key, Shift+F10)', () => {
    expect(menuPosition({ button: 0, clientX: 0, clientY: 0, currentTarget: el })).toEqual({
      top: 232,
      left: 66,
    });
  });
});

describe('keepNativeMenu', () => {
  it('is false for a plain element', () => {
    const div = document.createElement('div');
    expect(keepNativeMenu({ shiftKey: false, target: div, currentTarget: div })).toBe(false);
  });

  it('is false on a checkbox, which has no use for the browser menu', () => {
    const box = document.createElement('input');
    box.type = 'checkbox';
    expect(keepNativeMenu({ shiftKey: false, target: box, currentTarget: box })).toBe(false);
  });
});

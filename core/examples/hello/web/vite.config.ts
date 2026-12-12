// file: core/examples/hello/web/vite.config.ts
// guid: 8c1f5a39-2d64-4e07-b8a2-0f6d3e9c1b75

import { defineConfig, mergeConfig } from 'vitest/config';
import { mediacore } from '@mediacore/shell/vite';

export default mergeConfig(mediacore({ appId: 'hello' }), defineConfig({
  test: { environment: 'jsdom', globals: true, include: ['src/**/*.test.{ts,tsx}'] },
}));

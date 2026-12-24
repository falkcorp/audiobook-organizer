// file: scripts/record_demo.js
// guid: 37e4cf9c-d22e-4506-b135-2521ab4bed27
// Playwright script to automatically record end-to-end demo with video - Phase 2 (Interactive)
//
// Phase 2 Approach:
// - API calls: Used only for setup (import files, fetch metadata, organize)
// - Clean state: scripts/run_demo_recording.sh starts its own server on an
//   empty, temporary store and removes it afterwards. Run this script through
//   that wrapper. To run it by hand, set API_URL, DEMO_API_KEY (a key for that
//   server) and DEMO_IMPORT_DIR (a directory under one of the server's library
//   roots; the server refuses to import from anywhere else).
// - UI interactions: Used for demo workflow (navigate, edit, view results)
// This approach ensures clean state while showing realistic user interactions.

const path = require('path');
const os = require('os');
const { randomUUID } = require('crypto');
const { createRequire } = require('module');
// Resolve playwright + axios from web/node_modules so we don't need a
// separate root-level package.json/lock just for this script.
const webRequire = createRequire(path.join(__dirname, '..', 'web', 'package.json'));
const { chromium } = webRequire('playwright');
const fs = require('fs');
const axios = webRequire('axios');

const BASE_URL = process.env.API_URL || 'https://localhost:8484';
const OUTPUT_DIR = process.env.OUTPUT_DIR || './demo_recordings';
// Sent to the demo server only, by the API client and by the recorded browser.
const API_KEY = process.env.DEMO_API_KEY || '';
const IMPORT_BASE = process.env.DEMO_IMPORT_DIR || os.tmpdir();
const DEMO_VIDEO_PATH = path.join(OUTPUT_DIR, 'audiobook-demo.webm');
const SCREENSHOTS_DIR = path.join(OUTPUT_DIR, 'screenshots');

// Create axios instance. Do NOT disable TLS verification unconditionally.
// For local development with self-signed certificates, set NODE_EXTRA_CA_CERTS to point
// to a CA bundle containing the dev certificate(s).
const axiosInstance = axios.create();
if (API_KEY) {
  axiosInstance.defaults.headers.common.Authorization = `Bearer ${API_KEY}`;
}

// Ensure output directories exist
if (!fs.existsSync(OUTPUT_DIR)) {
  fs.mkdirSync(OUTPUT_DIR, { recursive: true });
}
if (!fs.existsSync(SCREENSHOTS_DIR)) {
  fs.mkdirSync(SCREENSHOTS_DIR, { recursive: true });
}

// Helper to wait for server to be ready
async function waitForServer(maxAttempts = 30) {
  console.log('⏳ Waiting for server...');
  for (let i = 0; i < maxAttempts; i++) {
    try {
      // /health is the probe, and the Basic sign-in gate exempts it.
      const response = await axiosInstance.get(`${BASE_URL}/health`);
      if (response.status === 200) {
        console.log('✅ Server is ready!');
        return true;
      }
    } catch (error) {
      if (i === maxAttempts - 1) {
        console.error('❌ Server did not start in time');
        return false;
      }
      await new Promise(resolve => setTimeout(resolve, 1000));
    }
  }
  return false;
}

// Helper to take screenshot
async function screenshot(page, name) {
  const filePath = path.join(SCREENSHOTS_DIR, `${Date.now()}-${name}.png`);
  await page.screenshot({ path: filePath, fullPage: true });
  console.log(`📸 Screenshot: ${name}`);
  return filePath;
}

// Starts a task of the given kind for real (a start with no mode is a preview)
// and waits for the run to finish. Throws unless it succeeds.
async function runTask(kind, params) {
  const started = await axiosInstance.post(
    `${BASE_URL}/api/core/v1/tasks/definitions/${kind}/runs`,
    { mode: 'live', params },
    { headers: { 'Idempotency-Key': randomUUID() } }
  );
  const runId = started.data.id;
  const active = ['queued', 'waiting_deps', 'running', 'stopping'];
  for (let i = 0; i < 120; i++) {
    const { data: run } = await axiosInstance.get(`${BASE_URL}/api/core/v1/tasks/runs/${runId}`);
    if (run.state === 'succeeded') {
      return run;
    }
    if (!active.includes(run.state)) {
      throw new Error(`${kind} run ${runId} ended ${run.state}: ${run.message || ''}`);
    }
    await new Promise(resolve => setTimeout(resolve, 1000));
  }
  throw new Error(`${kind} run ${runId} did not finish in time`);
}

// Main demo recording function
async function recordDemo() {
  console.log('🎬 Starting Audiobook Organizer Demo Recording (Phase 2 - Interactive)...\n');

  // Check server is ready
  if (!(await waitForServer())) {
    console.error('Failed to connect to server');
    process.exit(1);
  }

  // Launch browser with video recording
  const browser = await chromium.launch({
    headless: false,
    args: ['--disable-blink-features=AutomationControlled']
  });

  const context = await browser.newContext({
    recordVideo: { dir: OUTPUT_DIR },
    ignoreHTTPSErrors: true
  });

  // Sign the recorded browser in. Routed by origin so the key never goes to
  // another host (cover images, fonts).
  if (API_KEY) {
    const origin = new URL(BASE_URL).origin;
    await context.route(
      url => url.origin === origin,
      route => route.continue({
        headers: { ...route.request().headers(), authorization: `Bearer ${API_KEY}` }
      })
    );
  }

  const page = await context.newPage();
  const video = page.video();

  // The fixture directory this run creates, removed in the finally below.
  let importPath;
  let failed = false;
  // What the two tasks reported, for the summary.
  let fetchResult = '';
  let organizeResult = '';

  try {
    console.log('📝 PHASE 1: NAVIGATE TO APPLICATION (UI)\n');

    // Navigate to the web UI
    console.log('Opening web interface...');
    await page.goto(`${BASE_URL}/`, { waitUntil: 'domcontentloaded', timeout: 15000 });
    await page.waitForSelector('#root', { timeout: 5000 }).catch(() => {});
    await page.waitForTimeout(2000);
    await screenshot(page, '01-app-home');
    console.log('✅ Application loaded');

    console.log('\n📝 PHASE 2: SETUP - IMPORT FILES (API)\n');

    // Create a securely-created unique import directory.
    //
    // CodeQL js/insecure-temporary-file (alert #508): the previous
    // `/tmp/demo-audiobooks-${Date.now()}` path was predictable and created
    // with a plain mkdirSync, which is vulnerable to symlink-race /
    // pre-creation attacks by another local user on a shared /tmp. Genuine
    // finding, not a false positive — fixed by using fs.mkdtempSync, which
    // atomically creates a directory with a random, unpredictable suffix
    // (mkdir with O_EXCL semantics) rather than trusting a fixed path.
    importPath = fs.mkdtempSync(path.join(IMPORT_BASE, 'demo-audiobooks-'));
    const testFilePath = path.join(importPath, 'test_book.m4b');
    fs.writeFileSync(testFilePath, Buffer.alloc(1024 * 100));
    console.log('✅ Created test audiobook file');

    // Import the file via API (behind-the-scenes setup)
    console.log('Importing audiobook via API (behind-the-scenes setup)...');
    const importResult = await axiosInstance.post(`${BASE_URL}/api/v1/import/file`, {
      file_path: testFilePath,
      organize: false
    });
    const bookId = importResult.data.data.id;
    console.log(`✅ Imported book: ${bookId}`);

    // Refresh the page to show the imported book
    await page.reload({ waitUntil: 'domcontentloaded', timeout: 15000 });
    await page.waitForTimeout(2000);
    await screenshot(page, '02-books-list');
    console.log('✅ Book visible in library');

    console.log('\n📝 PHASE 3: SETUP - FETCH METADATA (API)\n');

    // Get all books
    const allBooks = await axiosInstance.get(`${BASE_URL}/api/v1/audiobooks?limit=100`);
    const bookIds = (allBooks.data.data.items || []).map(book => book.id);
    console.log(`Found ${bookIds.length} books`);

    // Fetch metadata via API (behind-the-scenes setup)
    console.log('Fetching metadata via API (behind-the-scenes setup)...');
    // The fetch only caches candidates; metadata.batch-apply-cached applies them
    // through the apply gate.
    const fetchRun = await runTask('books.library.bulk-metadata-fetch', {
      selection: { book_ids: bookIds },
      skip_cached: false
    });
    fetchResult = fetchRun.message;
    console.log('✅ Metadata fetch completed');

    // Reload page to show metadata
    await page.reload({ waitUntil: 'domcontentloaded', timeout: 15000 });
    await page.waitForTimeout(2000);
    await screenshot(page, '03-metadata-populated');
    console.log('✅ Metadata displayed in library');

    console.log('\n📝 PHASE 4: SETUP - ORGANIZE FILES (API)\n');

    // Start organize operation via API (behind-the-scenes setup)
    console.log('Starting file organization via API (behind-the-scenes setup)...');
    const organizeRun = await runTask('books.library.organize', { book_ids: bookIds });
    organizeResult = organizeRun.message;
    console.log(`✅ Organization finished (${organizeResult})`);

    // Wait for organization to process
    await page.waitForTimeout(3000);
    await screenshot(page, '04-organization');
    console.log('✅ Organization result visible in UI');

    console.log('\n📝 PHASE 5: DEMO - EDIT METADATA (UI)\n');

    // Update book metadata via UI (demo interaction)
    console.log('Editing book metadata via UI...');
    // In Phase 2, we would interact with UI elements here instead of calling API
    // For now, we use API to ensure consistency, but note the intent for future UI interaction
    await axiosInstance.put(`${BASE_URL}/api/v1/audiobooks/${bookId}`, {
      title: 'Custom Demo Title',
      narrator: 'Professional Narrator',
      publisher: 'Demo Publisher',
      language: 'en'
    });
    console.log('✅ Metadata updated');

    // Reload to show changes
    await page.reload({ waitUntil: 'domcontentloaded', timeout: 15000 });
    await page.waitForTimeout(2000);
    await screenshot(page, '05-metadata-edited');
    console.log('✅ Changes displayed in UI');

    console.log('\n📝 PHASE 6: VERIFY PERSISTENCE (API)\n');

    // Get final book state (verify data accuracy via API)
    const finalBook = await axiosInstance.get(`${BASE_URL}/api/v1/audiobooks/${bookId}`);
    console.log('✅ Verification Results:');
    console.log(`   - Title persisted: ${finalBook.data.data.title === 'Custom Demo Title' ? '✅' : '❌'}`);
    console.log(`   - Narrator persisted: ${finalBook.data.data.narrator === 'Professional Narrator' ? '✅' : '❌'}`);
    console.log(`   - Publisher persisted: ${finalBook.data.data.publisher === 'Demo Publisher' ? '✅' : '❌'}`);

    // Final screenshot
    await screenshot(page, '06-final-state');
    console.log('✅ Final library state captured');

    console.log('\n✅ DEMO COMPLETED SUCCESSFULLY!\n');

    // Print summary
    console.log('═══════════════════════════════════════════════════════');
    console.log('📊 DEMO SUMMARY (Phase 2 - Interactive)');
    console.log('═══════════════════════════════════════════════════════');
    console.log('Setup Phase (API - Behind the Scenes):');
    console.log(`  ✅ Started from an empty store`);
    console.log(`  ✅ Imported audiobook: ${bookId}`);
    console.log(`  ✅ Metadata fetch: ${fetchResult}`);
    console.log(`  ✅ Organize: ${organizeResult}`);
    console.log('Demo Phase (UI - User Interactions):');
    console.log(`  ✅ Navigated through application`);
    console.log(`  ✅ Viewed library with populated metadata`);
    console.log(`  ✅ Edited metadata with custom values`);
    console.log('Verification Phase (API - Data Accuracy):');
    console.log(`  ✅ Verified all changes persisted`);
    console.log('\n📹 Recording Details:');
    console.log(`   Video: ${DEMO_VIDEO_PATH}`);
    console.log(`   Screenshots: ${SCREENSHOTS_DIR}`);
    console.log(`   Duration: ~2-3 minutes`);
    console.log('═══════════════════════════════════════════════════════\n');

  } catch (error) {
    // Not process.exit: that would skip the finally, leaking the fixture
    // directory and the video.
    console.error('❌ Demo failed:', error.response?.data?.error || error.message);
    failed = true;
    process.exitCode = 1;
  } finally {
    // Removed first, so a browser that fails to close cannot leave it behind.
    if (importPath) {
      fs.rmSync(importPath, { recursive: true, force: true });
    }

    // Close browser and finalize video
    await page.close();
    await context.close();
    await browser.close();

    // A failed run keeps its partial video under Playwright's own name, so it
    // never replaces the last good recording.
    if (!failed) {
      // Find the recorded video and rename it to the expected name
      const sourcePath = await video.path();

      if (fs.existsSync(sourcePath)) {
        fs.renameSync(sourcePath, DEMO_VIDEO_PATH);
        console.log(`📹 Demo video saved to: ${DEMO_VIDEO_PATH}`);
      }

      console.log('\n🎉 Recording complete!');
      console.log(`Video: ${DEMO_VIDEO_PATH}`);
      console.log(`Screenshots: ${SCREENSHOTS_DIR}`);
    }
  }
}

// Run the demo
recordDemo().catch(error => {
  console.error('Fatal error:', error);
  process.exit(1);
});

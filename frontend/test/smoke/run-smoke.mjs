// Runtime smoke test for the Atelier frontend, with no Go backend.
//
//   npm run smoke                          run the session against the working tree
//   npm run smoke -- --baseline <git-ref>  also run it against a clean worktree of
//                                          <git-ref> and diff the two step by step
//   npm run smoke -- --keep                keep the per-step DOM snapshots and the
//                                          report (the path is printed)
//
// It serves the frontend through vite with test/smoke/stubs.js injected ahead of
// the app (fake Wails bindings and runtime over a fixed fake workspace — no
// config read, no keychain, no network), drives headless Chrome over the
// DevTools protocol through SCENARIO, and records each step's DOM, the console
// errors and uncaught exceptions, and the ordered backend binding calls.
//
// A run fails when a step's action can't find its target or anything logs an
// error (404s for favicon.ico and /atelier-artifact/ files are expected without
// a backend). With --baseline it also fails when any step's DOM or binding
// calls differ from the baseline's — the check for a behavior-neutral change. A
// deliberate UI change shows up as a diff to read, not a failure to suppress.
//
// Needs Node 22+ (global WebSocket) and Chrome — any Chromium binary through
// CHROME_PATH. Everything else is already in node_modules. A run takes about a
// minute and a quarter; --baseline runs the session twice.
import {execFileSync, spawn} from 'node:child_process';
import {existsSync, mkdtempSync, readFileSync, rmSync, symlinkSync, unlinkSync, writeFileSync} from 'node:fs';
import {createServer as createNetServer} from 'node:net';
import {tmpdir} from 'node:os';
import {dirname, join} from 'node:path';
import {fileURLToPath} from 'node:url';
import {createServer as createViteServer} from 'vite';
import react from '@vitejs/plugin-react';

const here = dirname(fileURLToPath(import.meta.url));
const frontendRoot = join(here, '..', '..');
const repoRoot = join(frontendRoot, '..');

const args = process.argv.slice(2);
const keep = args.includes('--keep');
const baselineIndex = args.indexOf('--baseline');
const baselineRef = baselineIndex === -1 ? null : args[baselineIndex + 1];
if (baselineIndex !== -1 && (!baselineRef || baselineRef.startsWith('--'))) {
  usageError('--baseline needs a git ref (a commit, branch, or tag)');
}
if (typeof WebSocket === 'undefined') {
  usageError(`npm run smoke needs Node 22+ for the global WebSocket (this is ${process.version})`);
}
const CHROME = process.env.CHROME_PATH || [
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  '/Applications/Chromium.app/Contents/MacOS/Chromium',
  '/usr/bin/google-chrome',
  '/usr/bin/chromium',
  '/usr/bin/chromium-browser',
].find((path) => existsSync(path));
if (!CHROME) {
  usageError('no Chrome found; set CHROME_PATH to a Chrome or Chromium binary');
}

function usageError(message) {
  console.error(`smoke: ${message}`);
  process.exit(2);
}

// The session. Each step runs one in-page expression (it may return a promise)
// and then waits for the app to settle. The expression's value is the step's
// action result: false or undefined means the target wasn't found.
const SCENARIO = [
  ['initial', 'true', 0],
  ['conversation', `__smoke.click('.history-open', 'Storyboard ideas')`, 2000],
  ['mention-open', `__smoke.type('textarea', 'Look at @img')`, 600],
  ['mention-closed', `__smoke.key('textarea', 'Escape')`, 400],
  ['stream-start', `__smoke.type('textarea', 'Hello there') && __smoke.key('textarea', 'Enter')`, 1200],
  ['stream-mid', `(() => {
    const s = window.__atelier.lastStream;
    if (!s) return false;
    const base = {requestID: s.requestID, conversationId: s.conversationId || 'conv_alpha'};
    window.__atelier.emit('chat:chunk', {...base, content: 'Hi! ', done: false});
    window.__atelier.emit('chat:chunk', {...base, content: 'How can I help?', done: false});
    window.__atelier.emit('atelier:harness-run', {requestId: s.requestID, conversationId: base.conversationId, run: {status: 'running', steps: [
      {kind: 'triage', status: 'completed', provider: 'ollama', model: 'qwen3:8b', durationMs: 400},
      {kind: 'tool_call', status: 'running', summary: 'running run_command'},
    ]}});
    window.__atelier.emit('atelier:tool-permission', {id: 'perm_1', requestID: s.requestID, conversationId: base.conversationId, toolName: 'run_command', action: 'execute', summary: 'List the workspace', command: ['ls', '-la'], cwd: '/Users/ana/work'});
    return true;
  })()`, 800],
  ['permission-allow', `__smoke.click('.tool-permission-actions button.primary')`, 800],
  ['stream-done', `(() => {
    const s = window.__atelier.lastStream;
    if (!s) return false;
    return window.__atelier.emit('chat:chunk', {requestID: s.requestID, conversationId: s.conversationId || 'conv_alpha', done: true, model: 'qwen3:8b', provider: 'ollama'}) > 0;
  })()`, 2000],
  // A large clip dropped on the composer stages in the background, and Enter
  // pressed while it is still uploading must WAIT for it: the request that
  // goes out carries the staged video, rather than the clip turning up in the
  // composer afterwards for the next message. The upload answers each of the
  // clip's two slices after 250ms, so the Enter below lands mid-upload.
  ['staging-enter', `(() => {
    window.__smokeStreamBefore = window.__atelier.lastStream && window.__atelier.lastStream.requestID;
    const file = new File([new Uint8Array(25 * 1024 * 1024)], 'clip.mp4', {type: 'video/mp4'});
    const transfer = new DataTransfer();
    transfer.items.add(file);
    document.querySelector('.composer').dispatchEvent(new DragEvent('drop', {bubbles: true, cancelable: true, dataTransfer: transfer}));
    return new Promise((resolve) => {
      const started = performance.now();
      (function pressEnterOnTheStagingRow() {
        if (document.querySelector('.composer-staging-row')) {
          __smoke.type('textarea', 'Describe this clip') && __smoke.key('textarea', 'Enter');
          resolve(true);
        } else if (performance.now() - started > 5000) {
          resolve(false);
        } else {
          setTimeout(pressEnterOnTheStagingRow, 20);
        }
      })();
    });
  })()`, 300],
  ['staging-sent', `new Promise((resolve) => {
    const expected = '/atelier-artifact/Users/ana/.atelier/history/uploads/up_smoke.mp4';
    const started = performance.now();
    (function checkTheRequest() {
      const sent = window.__atelier.lastStream;
      if (sent && sent.requestID !== window.__smokeStreamBefore) {
        const last = sent.messages[sent.messages.length - 1];
        const ok = last.content === 'Describe this clip' && !!last.videos && last.videos.length === 1 && last.videos[0] === expected;
        if (ok) {
          // End the turn the way the backend does, so no stream is left in flight.
          window.__atelier.emit('chat:chunk', {requestID: sent.requestID, conversationId: sent.conversationId || 'conv_alpha', done: true, model: 'qwen3:8b', provider: 'ollama'});
        }
        resolve(ok);
      } else if (performance.now() - started > 5000) {
        resolve(false);
      } else {
        setTimeout(checkTheRequest, 20);
      }
    })();
  })`, 1500],
  ['editor-open', `__smoke.click('button[title="Open in the markdown editor"]')`, 1500],
  ['editor-close', `__smoke.click('button[aria-label="Close editor"]')`, 1000],
  ['assets-panel', `__smoke.click('button[aria-label="Show assets panel"]')`, 1500],
  ['assets-image', `__smoke.click('button[aria-label="Open generated image 1"]')`, 800],
  ['preview-closed', `__smoke.click('button[aria-label="Close image preview"]')`, 600],
  // A saved comic and a saved composition are @-mentionable like every other
  // asset: each card carries the reference button, which puts the asset's
  // token in the composer, and the typed menu lists each under its own glyph
  // — never as an image thumbnail of its .json URL.
  ['assets-reference-buttons', `(() => {
    const reference = (kind) => document.querySelectorAll('.asset-card.asset-' + kind + ' .asset-reference-button').length;
    return document.querySelectorAll('.asset-card.asset-comic').length === 1 && reference('comic') === 1
      && document.querySelectorAll('.asset-card.asset-composition').length === 1 && reference('composition') === 1 && reference('image') === 1;
  })()`, 400],
  ['assets-comic-referenced', `__smoke.click('.asset-card.asset-comic .asset-reference-button') && __smoke.waitFor(() => document.querySelector('textarea').value.includes('@cbc_89abcdef '))`, 800],
  ['assets-comic-cleared', `__smoke.type('textarea', '')`, 400],
  ['assets-composition-referenced', `__smoke.click('.asset-card.asset-composition .asset-reference-button') && __smoke.waitFor(() => document.querySelector('textarea').value.includes('@cmp_456789ab '))`, 800],
  ['assets-composition-cleared', `__smoke.type('textarea', '')`, 400],
  ['mention-comic-open', `__smoke.type('textarea', 'Look at @cbc') && __smoke.waitFor('.mention-list .mention-item')`, 600],
  ['mention-comic-listed', `(() => {
    const items = document.querySelectorAll('.mention-list .mention-item');
    return items.length === 1 && items[0].querySelector('.mention-icon')?.textContent === '📚'
      && items[0].querySelector('.mention-name')?.textContent === 'cbc_89abcdef'
      && (items[0].querySelector('.mention-hint')?.textContent || '').startsWith('comic · ')
      && items[0].querySelector('img') === null;
  })()`, 400],
  ['mention-comic-closed', `__smoke.key('textarea', 'Escape') && __smoke.type('textarea', '')`, 400],
  ['mention-composition-open', `__smoke.type('textarea', 'Look at @cmp') && __smoke.waitFor('.mention-list .mention-item')`, 600],
  ['mention-composition-listed', `(() => {
    const items = document.querySelectorAll('.mention-list .mention-item');
    return items.length === 1 && items[0].querySelector('.mention-icon')?.textContent === '🎬'
      && items[0].querySelector('.mention-name')?.textContent === 'cmp_456789ab'
      && (items[0].querySelector('.mention-hint')?.textContent || '').startsWith('composition · ')
      && items[0].querySelector('img') === null;
  })()`, 400],
  // Accepted from the menu, the token resolves into its chip. The item
  // accepts on mousedown (so the textarea never loses focus), not on click.
  ['mention-composition-accepted', `(() => {
    const item = document.querySelector('.mention-list .mention-item');
    if (!item) return false;
    item.dispatchEvent(new MouseEvent('mousedown', {bubbles: true, cancelable: true}));
    return __smoke.waitFor(() => !document.querySelector('.mention-list') && document.querySelectorAll('.mention-chip').length === 1
      && document.querySelector('.mention-chip').textContent === '@cmp_456789ab');
  })()`, 600],
  ['mention-composition-closed', `__smoke.type('textarea', '') && __smoke.waitFor(() => !document.querySelector('.mention-chip'))`, 400],
  // Sent, the mention rides the request as the comic's full id and the user's
  // live message carries the comic's card at once — a comic reaches a message
  // only by mention, so that card is how the reference shows before a reload.
  // The turn is then ended the way the backend ends one.
  ['comic-mention-sent', `__smoke.type('textarea', '@cbc_89abcdef what is on page 2?') && __smoke.key('textarea', 'Enter')`, 1200],
  ['comic-mention-checked', `new Promise((resolve) => {
    const started = performance.now();
    (function checkTheRequest() {
      const sent = window.__atelier.lastStream;
      const last = sent && sent.messages[sent.messages.length - 1];
      const carried = !!sent && JSON.stringify(sent.referencedAssetIds) === JSON.stringify(['cbc_89abcdef01234567'])
        && last.content === '@cbc_89abcdef what is on page 2?';
      const card = [...document.querySelectorAll('.chat-transcript-card')].some((el) => (el.querySelector('.chat-transcript-name')?.textContent || '').includes('📚 Comic · cbc_89abcdef'));
      if (carried && card) {
        const base = {requestID: sent.requestID, conversationId: sent.conversationId || 'conv_alpha'};
        window.__atelier.emit('chat:chunk', {...base, content: 'Three panels, a balloon over the first.', done: false});
        window.__atelier.emit('chat:chunk', {...base, done: true, model: 'qwen3:8b', provider: 'ollama'});
        resolve(true);
      } else if (performance.now() - started > 5000) {
        resolve(false);
      } else {
        setTimeout(checkTheRequest, 20);
      }
    })();
  })`, 2000],
  // The same for a saved composition: its mention rides the request as the
  // cmp_ id and the live message carries the composition's card.
  ['composition-mention-sent', `__smoke.type('textarea', '@cmp_456789ab how long is the still?') && __smoke.key('textarea', 'Enter')`, 1200],
  ['composition-mention-checked', `new Promise((resolve) => {
    const started = performance.now();
    (function checkTheRequest() {
      const sent = window.__atelier.lastStream;
      const last = sent && sent.messages[sent.messages.length - 1];
      const carried = !!sent && JSON.stringify(sent.referencedAssetIds) === JSON.stringify(['cmp_456789abcdef0123'])
        && last.content === '@cmp_456789ab how long is the still?';
      const cards = [...document.querySelectorAll('.chat-transcript-card')].map((el) => el.querySelector('.chat-transcript-name')?.textContent || '');
      const card = cards.filter((name) => name.includes('🎬 Composition · cmp_456789ab')).length === 1
        && cards.filter((name) => name.includes('📚 Comic · cbc_89abcdef')).length === 1;
      if (carried && card) {
        const base = {requestID: sent.requestID, conversationId: sent.conversationId || 'conv_alpha'};
        window.__atelier.emit('chat:chunk', {...base, content: 'The still holds for four seconds.', done: false});
        window.__atelier.emit('chat:chunk', {...base, done: true, model: 'qwen3:8b', provider: 'ollama'});
        resolve(true);
      } else if (performance.now() - started > 5000) {
        resolve(false);
      } else {
        setTimeout(checkTheRequest, 20);
      }
    })();
  })`, 2000],
  // The comic editor, on the draft ＋ New comic opens. The conversation's image
  // goes into the art tray through the tray's picker, the page is lettered
  // with plain text, Book Details is typed and applied and then filled from
  // the saved profile, a title & copyright page and a back cover over art
  // picked from the image grid are inserted, the lettered page becomes the
  // front cover and takes its credits, the profile is renamed, saved, and
  // deleted in the manager, the book is saved to the conversation, and
  // Publish runs an export to its completion before the editor closes.
  ['comic-open', `__smoke.click('button[aria-label="New comic"]') && __smoke.waitFor('.comic-editor')`, 1000],
  ['comic-art-picker', `__smoke.click('.comic-tray button', 'Add art') && __smoke.waitFor('.composition-media-picker')`, 500],
  ['comic-art-added', `(async () => {
    if (!__smoke.click('.composition-media-picker li > button:not(.composition-picker-preview)')) return false;
    return __smoke.waitFor('.comic-tray-item');
  })()`, 500],
  ['comic-art-picker-closed', `(async () => {
    if (!__smoke.click('.composition-media-picker-head button', 'Done')) return false;
    return __smoke.waitFor(() => !document.querySelector('.composition-media-picker'));
  })()`, 400],
  ['comic-plain-add', `__smoke.click('button[aria-label^="Add plain text"]') && __smoke.waitFor('.comic-page-svg .comic-text-plain.selected')`, 400],
  ['comic-plain-typed', `(async () => {
    if (!__smoke.field('Text', 'STARLIGHT RUNNER', '.comic-inspector')) return false;
    return __smoke.waitFor(() => document.querySelector('.comic-page-svg .comic-text-plain text')?.textContent.includes('STARLIGHT'));
  })()`, 400],
  ['comic-deselected', `__smoke.key('.comic-page-svg', 'Escape') && __smoke.waitFor(() => !document.querySelector('.comic-text.selected'))`, 400],
  // The title and the date are each book's own: typed and applied first, so
  // the profile's "{year}" resolves against a date the book really has.
  ['comic-details-open', `__smoke.click('.comic-toolbar button', 'Details…') && __smoke.waitFor('#comic-details-title')`, 400],
  ['comic-details-titled', `(async () => {
    if (!__smoke.field('Title *', 'Starlight Runner', '.comic-modal')) return false;
    if (!__smoke.field('Publication Date', '2026-05-01', '.comic-modal')) return false;
    if (!__smoke.click('.comic-modal-foot button', 'Apply details')) return false;
    return __smoke.waitFor(() => !document.querySelector('#comic-details-title') && document.querySelector('.comic-name')?.value === 'Starlight Runner');
  })()`, 400],
  // Fill in copies the profile's own fields onto the book and into the form:
  // the publisher, the series, the copyright line with the book's year.
  ['comic-details-filled', `(async () => {
    if (!__smoke.click('.comic-toolbar button', 'Details…') || !await __smoke.waitFor('#comic-details-title')) return false;
    // The copyright field types "(c)" as ©, and offers the line from the
    // credits before any profile fills it.
    if (!__smoke.field('Author / Writer *', 'Ana Lima, Bo Chen', '.comic-modal')) return false;
    if (!__smoke.field('Copyright', '(c) draft', '.comic-modal')) return false;
    if (!await __smoke.waitFor(() => __smoke.fieldValue('Copyright', '.comic-modal') === '© draft')) return false;
    if (!__smoke.click('.comic-modal button', 'Fill from credits')) return false;
    if (!await __smoke.waitFor(() => __smoke.fieldValue('Copyright', '.comic-modal') === '© 2026 Ana Lima and Bo Chen')) return false;
    if (!__smoke.click('.comic-modal button', 'Fill in')) return false;
    const filled = () => __smoke.fieldValue('Publisher', '.comic-modal') === 'Northlight Press'
      && __smoke.fieldValue('Series', '.comic-modal') === 'Starlight'
      && __smoke.fieldValue('Copyright', '.comic-modal') === '© 2026 Ada Lovelace';
    if (!await __smoke.waitFor(filled)) return false;
    if (!__smoke.click('.comic-modal-foot button', 'Apply details')) return false;
    return __smoke.waitFor(() => !document.querySelector('#comic-details-title'));
  })()`, 400],
  ['comic-insert-open', `__smoke.click('.comic-page-add', 'Publishing page…') && __smoke.waitFor('#comic-insert-title')`, 400],
  ['comic-title-inserted', `__smoke.click('.comic-modal-foot button', 'Insert page')`, 600],
  // The toast names what landed. It is dismissed in the step that checks it,
  // so no later snapshot depends on when its 6s lifetime ends.
  ['comic-title-checked', `(() => {
    const toast = __smoke.find('.toast', 'Title & copyright inserted');
    __smoke.dismissToasts();
    return !!toast && !document.querySelector('#comic-insert-title')
      && __smoke.find('.comic-type-badge', 'Title & copyright') !== null
      && document.querySelectorAll('.comic-page-tab.section-front').length === 1
      && document.querySelectorAll('.comic-page-tab').length === 2;
  })()`, 400],
  ['comic-back-cover-open', `(async () => {
    if (!__smoke.click('.comic-page-add', 'Publishing page…') || !await __smoke.waitFor('#comic-insert-title')) return false;
    if (!__smoke.check('Back cover', '.comic-modal')) return false;
    if (!await __smoke.waitFor(() => __smoke.find('.comic-modal-body button', 'Choose artwork…') !== null)) return false;
    return __smoke.click('.comic-modal-body button', 'Choose artwork…') && __smoke.waitFor('.comic-modal-top');
  })()`, 600],
  // The art tray's image is the grid's first tile. Choosing it measures the
  // ref, closes the grid, and leaves the dialog holding the artwork.
  ['comic-back-cover-art', `(async () => {
    if (!__smoke.click('.comic-pick-item')) return false;
    return __smoke.waitFor(() => !document.querySelector('.comic-modal-top') && __smoke.find('.comic-modal-body button', 'Replace artwork…') !== null);
  })()`, 500],
  ['comic-back-cover-inserted', `__smoke.click('.comic-modal-foot button', 'Insert page')`, 600],
  ['comic-back-cover-checked', `(() => {
    const toast = __smoke.find('.toast', 'Back cover inserted');
    __smoke.dismissToasts();
    return !!toast && !document.querySelector('#comic-insert-title')
      && document.querySelectorAll('.comic-page-tab').length === 3
      && document.querySelectorAll('.comic-page-tab.section-back').length === 1
      && document.querySelectorAll('.comic-page-svg .comic-panel-bg').length === 1;
  })()`, 400],
  // The lettered page is page 2 now, the front matter leading. Made the front
  // cover it is pinned to page 1, and the inspector shows it at bookstore
  // size once the edit settles.
  ['comic-cover-role', `(async () => {
    const tabs = document.querySelectorAll('.comic-page-tab [role=tab]');
    if (tabs.length !== 3) return false;
    tabs[1].click();
    if (!await __smoke.waitFor(() => document.querySelector('.comic-page-svg .comic-text-plain') !== null)) return false;
    return __smoke.select('.comic-inspector select', 'front-cover') && __smoke.waitFor('.comic-cover-thumb:not(.comic-cover-thumb-empty)');
  })()`, 800],
  // The title typed by hand is already on the page: the action adds the
  // series line above it and the credits and the publisher below, and never
  // repeats the title. The thumbnail re-renders once the lettering lands.
  ['comic-cover-lettered', `(async () => {
    const before = document.querySelector('.comic-cover-thumb')?.getAttribute('src');
    const lettering = () => [...document.querySelectorAll('.comic-page-svg .comic-text-plain text')].map((el) => el.textContent);
    if (!__smoke.click('.comic-inspector button', 'Add title & credits')) return false;
    if (!await __smoke.waitFor(() => document.querySelector('.comic-cover-thumb')?.getAttribute('src') !== before && lettering().length === 4)) return false;
    return lettering().filter((text) => text.toLowerCase().includes('runner')).length === 1
      && __smoke.find('.comic-inspector button', 'Add title & credits') === null;
  })()`, 600],
  // The profile manager opens above Book Details and leaves it open beneath.
  // The profile is renamed and saved — the manager's one write — then deleted
  // in its two clicks, and Escape closes the manager alone.
  ['comic-profiles-open', `(async () => {
    if (!__smoke.click('.comic-toolbar button', 'Details…') || !await __smoke.waitFor('#comic-details-title')) return false;
    return __smoke.click('.comic-modal button', 'Manage…') && __smoke.waitFor('#comic-profiles-title');
  })()`, 600],
  ['comic-profile-saved', `(async () => {
    if (!__smoke.field('Name', 'Northlight Press Ltd', '.comic-modal-above')) return false;
    if (!__smoke.click('.comic-modal-above button', 'Save profile')) return false;
    return __smoke.waitFor(() => __smoke.find('.comic-modal-above p', 'unsaved changes') === null && __smoke.fieldValue('Name', '.comic-modal-above') === 'Northlight Press Ltd');
  })()`, 700],
  ['comic-profile-deleted', `(async () => {
    if (!__smoke.click('.comic-modal-above button', 'Delete profile')) return false;
    if (!await __smoke.waitFor(() => __smoke.find('.comic-modal-above button', 'Click again to delete') !== null)) return false;
    if (!__smoke.click('.comic-modal-above button', 'Click again to delete')) return false;
    return __smoke.waitFor(() => __smoke.find('.comic-modal-above button', 'Delete profile') === null && __smoke.fieldValue('Profile', '.comic-modal-above') === '');
  })()`, 700],
  ['comic-profiles-closed', `(async () => {
    if (!__smoke.key('.comic-modal-above input', 'Escape')) return false;
    return __smoke.waitFor(() => !document.querySelector('#comic-profiles-title') && !!document.querySelector('#comic-details-title'));
  })()`, 400],
  ['comic-details-closed', `(async () => {
    if (!__smoke.click('.comic-modal-foot button', 'Cancel')) return false;
    return __smoke.waitFor(() => !document.querySelector('#comic-details-title'));
  })()`, 400],
  ['comic-saved', `__smoke.click('.comic-toolbar button', 'Save to conversation')`, 1000],
  // The revision carries everything the session did: the schema, the name,
  // the typed date and the profile-filled credits, the lettered page pinned
  // as the front cover, the typed title page, and the back cover.
  ['comic-saved-checked', `(() => {
    const saved = window.__atelier.lastComicSave;
    __smoke.dismissToasts();
    if (!saved) return false;
    const doc = saved.doc;
    const pages = doc.pages.map((page) => \`\${page.role || '-'}:\${page.type || '-'}\`).join('|');
    return saved.conversationId === 'conv_alpha' && doc.schemaVersion === 3 && doc.name === 'Starlight Runner'
      && pages === 'front-cover:-|-:title-copyright|back-cover:-'
      && doc.publication.author === 'Ada Lovelace' && doc.publication.publisher === 'Northlight Press'
      && doc.publication.publicationDate === '2026-05-01'
      && doc.pages[0].texts.length === 4 && doc.pages[0].texts.every((text) => text.kind === 'plain')
      && doc.pages[2].panels.length === 1;
  })()`, 400],
  // Publish: the submission files are ticked on and the lettering is left
  // out of the EPUB's descriptions; then the export itself. The job answers
  // awaiting one render per page, the editor rasterizes each page on the
  // stage — switching the stage to it, and back to the page it started from —
  // and hands the PNGs back one by one, and the completion is replayed the
  // way Go reports it.
  ['comic-publish-open', `(() => { localStorage.setItem('atelier.comicExport.print', '{"layout":"poster","marginInches":"wide","duplex":"single-sided"}'); return true; })() && __smoke.click('.comic-toolbar button', 'Publish…') && __smoke.waitFor('#comic-export-title')`, 600],
  ['comic-publish-options', `__smoke.check('Print PDF', true, '.comic-modal') && __smoke.check('Submission Files', true, '.comic-modal') && __smoke.check('Read the lettering to screen readers', false, '.comic-modal')`, 400],
  ['comic-print-settings', `(async () => {
    if (!await __smoke.waitFor('.comic-print-sheets li')) return false;
    if (!await __smoke.waitFor(() => (window.__atelier.planPrintCalls || []).some((s) => s.layout === 'booklet' && s.duplex === 'auto' && s.marginInches === 0.25))) return false;
    if (!__smoke.field('Printer', 'manual', '.comic-modal')) return false;
    if (!await __smoke.waitFor(() => (window.__atelier.planPrintCalls || []).some((s) => s.duplex === 'manual')
      && document.querySelectorAll('.comic-print-sheets li').length === 2)) return false;
    if (!__smoke.check('Leave the inside covers blank', true, '.comic-modal')) return false;
    return __smoke.waitFor(() => (window.__atelier.planPrintCalls || []).some((s) => s.duplex === 'manual' && s.blankInsideCovers === true));
  })()`, 400],
  ['comic-export-folder', `(async () => {
    if (!__smoke.click('.comic-modal button', 'Choose…')) return false;
    return __smoke.waitFor(() => __smoke.fieldValue('Output Folder', '.comic-modal') === '/Users/ana/Desktop/starlight-runner');
  })()`, 400],
  ['comic-export-started', `(async () => {
    if (!__smoke.click('.comic-modal-foot button', 'Save & Export')) return false;
    return __smoke.waitFor(() => {
      const job = window.__atelier.lastComicExport;
      return !!job && job.op.status === 'packaging' && job.pages.length === 3;
    });
  })()`, 1000],
  ['comic-export-completed', `__smoke.completeComicExport()`, 600],
  ['comic-export-checked', `(() => {
    const job = window.__atelier.lastComicExport;
    if (!job || job.op.status !== 'completed') return false;
    const request = job.request;
    const coverPage = window.__atelier.lastComicSave.doc.pages[0].id;
    return request.formats.join(',') === 'epub,pdf,print,metadata' && request.print && request.print.duplex === 'manual' && request.print.blankInsideCovers === true && request.omitTranscripts === true
      && job.pages.map((page) => page.renderID).join('|') === 'crend_smoke_1|crend_smoke_2|crend_smoke_3'
      && job.pages.every((page) => page.width === 1655 && page.height === 2560 && page.bytes > 1000)
      && __smoke.find('.comic-export-status strong', 'Export complete') !== null
      && document.querySelectorAll('.comic-published-files li').length === job.op.files.length
      && document.querySelector('.comic-page-svg')?.getAttribute('data-page-id') === coverPage;
  })()`, 400],
  ['comic-publish-closed', `(async () => {
    if (!__smoke.click('.comic-modal-foot button', 'Close')) return false;
    return __smoke.waitFor(() => !document.querySelector('#comic-export-title'));
  })()`, 400],
  // An earlier revision is a branch point, not a one-way door — the composer's
  // and the document editors' rule. The book is lettered once more and saved
  // as a second revision, so the Edits panel holds two rows; the earlier row's
  // Use as source puts that revision back on the stage (its own button going
  // disabled, the newer row's coming alive), and Undo brings the lettering
  // back. Redo then returns to the revision, so the editor closes below with
  // nothing unsaved.
  ['comic-branch-edited', `(async () => {
    const lettering = () => document.querySelectorAll('.comic-page-svg .comic-text-plain').length;
    window.__smokeComicLettering = lettering();
    if (!__smoke.click('button[aria-label^="Add plain text"]')) return false;
    return __smoke.waitFor(() => lettering() === window.__smokeComicLettering + 1);
  })()`, 400],
  ['comic-branch-saved', `__smoke.click('.comic-toolbar button', 'Save revision')`, 1000],
  ['comic-branch-source', `(async () => {
    __smoke.dismissToasts();
    // The newest row is the revision on the stage, so only the earlier row's button is live.
    const buttons = [...document.querySelectorAll('.editor-op-list .editor-op-actions button')].filter((el) => el.textContent.trim() === 'Use as source');
    if (buttons.length !== 2 || !buttons[0].disabled || buttons[1].disabled) return false;
    const calledFrom = window.__atelier.calls.length;
    buttons[1].click();
    if (!await __smoke.waitFor(() => document.querySelectorAll('.comic-page-svg .comic-text-plain').length === window.__smokeComicLettering)) return false;
    return window.__atelier.calls.slice(calledFrom).includes('ResolveComicEditSource') && buttons[1].disabled && !buttons[0].disabled;
  })()`, 600],
  ['comic-branch-undone', `(async () => {
    if (!__smoke.click('.comic-toolbar button[title="Undo (⌘Z)"]')) return false;
    if (!await __smoke.waitFor(() => document.querySelectorAll('.comic-page-svg .comic-text-plain').length === window.__smokeComicLettering + 1)) return false;
    return __smoke.find('.comic-toolbar button[title="Redo (⇧⌘Z)"]')?.disabled === false;
  })()`, 400],
  ['comic-branch-redone', `(async () => {
    if (!__smoke.click('.comic-toolbar button[title="Redo (⇧⌘Z)"]')) return false;
    if (!await __smoke.waitFor(() => document.querySelectorAll('.comic-page-svg .comic-text-plain').length === window.__smokeComicLettering)) return false;
    return __smoke.find('.comic-toolbar button[title="Redo (⇧⌘Z)"]')?.disabled === true;
  })()`, 400],
  ['comic-closed', `__smoke.click('button[aria-label="Close editor"]') && __smoke.waitFor(() => !document.querySelector('.comic-editor'))`, 800],
  // The composer's preview freshness: render the seeded draft, land the
  // render, remove a clip — the Render button must light (its target only
  // exists lit) — re-render, land that too, then leave through the
  // discard-edits dialog.
  ['composer-open', `__smoke.click('button[aria-label="New composition"]')`, 1500],
  ['composer-render', `__smoke.click('.composition-stage-controls button', 'Render preview')`, 600],
  ['composer-rendered', `__smoke.completeRender()`, 800],
  ['composer-remove-clip', `__smoke.press('.composition-clip', 'vid_1a2b3c4d').then((pressed) => pressed && __smoke.click('button[aria-label="Remove clip"]'))`, 800],
  ['composer-rerender', `__smoke.click('button.composition-render-stale', 'Re-render preview')`, 600],
  ['composer-rerendered', `__smoke.completeRender()`, 800],
  // Auto-update: on, an undo back to the first render's timeline restages
  // that render instead of re-rendering, a new edit renders on its own after
  // the settle delay (replacing nothing yet), a second edit restarts it, and
  // the two auto renders share one row.
  ['composer-auto-menu', `__smoke.click('button.composition-auto-gear')`, 400],
  ['composer-auto-on', `__smoke.click('.composition-auto-menu button', 'Enable auto-update')`, 600],
  ['composer-auto-undo', `__smoke.undo()`, 900],
  ['composer-auto-restaged', `__smoke.staged('crend_1') && !document.querySelector('.composition-stage-badge') && document.querySelector('button.composition-auto-gear.on') !== null`, 200],
  ['composer-auto-edit', `__smoke.select('.composition-inspector select', 'blur')`, 1600],
  ['composer-auto-rendering', `(() => {
    const req = window.__atelier.lastRender;
    return !!req && req.auto === true && req.replace === true && __smoke.find('.composition-stage-badge', 'rendering the latest changes') !== null;
  })()`, 200],
  ['composer-auto-restart', `__smoke.select('.composition-inspector select', 'crop')`, 1600],
  ['composer-auto-landed', `__smoke.completeRender()`, 800],
  ['composer-auto-row', `(() => {
    const autoRows = [...document.querySelectorAll('.editor-op-title')].filter((el) => el.textContent.startsWith('Auto preview'));
    return autoRows.length === 1 && __smoke.staged(window.__atelier.lastRenderId) && !document.querySelector('.composition-stage-badge');
  })()`, 200],
  ['composer-close', `__smoke.click('button[aria-label="Close editor"]')`, 600],
  ['composer-discard', `__smoke.click('.move-dialog button', 'Discard changes')`, 1000],
  // The audio mix's export door (＋ Audio → Save & export → Download). An
  // audio-only export lands as an M4A and its row must hand Download to
  // SaveAudio: through SaveVideo the macOS panel appends the video extension
  // its allowed types demand, "….m4a.mp4". Auto-update is still on from the
  // composer flow above, so opening the mix also starts an auto preview the
  // export then yields — it stays queued here, and closing cancels it.
  ['audio-mix-open', `__smoke.openAudioMix()`, 2000],
  ['audio-mix-export', `__smoke.click('.editor-generate', 'Save & export')`, 800],
  ['audio-mix-exported', `__smoke.completeExport()`, 800],
  ['audio-mix-download', `(() => {
    const result = __smoke.downloadExport();
    const expected = JSON.stringify([{binding: 'SaveAudio', path: '/atelier-artifact/conv_alpha/aud_93f515c0ffee1234.m4a', suggestedName: 'swim---bgm-aud_93f515'}]);
    return !!result && result.called.join(',') === 'SaveAudio' && result.toasted && JSON.stringify(result.saved) === expected;
  })()`, 800],
  ['audio-mix-close', `__smoke.click('button[aria-label="Close editor"]')`, 600],
  ['row-menu', `__smoke.click('button[aria-label="More actions for Storyboard ideas"]')`, 800],
  ['menu-closed', `(() => { document.body.dispatchEvent(new MouseEvent('mousedown', {bubbles: true})); return true; })()`, 400],
  ['models-view', `__smoke.click('button[aria-label="Model overrides for this conversation"]')`, 1200],
  ['models-back', `__smoke.click('button.back-button')`, 800],
  ['usage-report', `__smoke.click('button[aria-label="Usage report for this conversation"]')`, 1500],
  ['usage-back', `__smoke.click('button.back-button')`, 800],
  // An uploaded library asset renders BOTH its delete pill and its Edit button
  // inside .asset-actions, and clicking Edit opens the video editor directly on
  // the ast_ upload under the active chat (Model A).
  ['library-upload', `__smoke.click('.history-open', 'Poster draft')`, 1200],
  ['library-upload-edit-open', `(() => {
    const card = [...document.querySelectorAll('.asset-card')].find((el) => el.getAttribute('title') === 'clip.mp4');
    if (!card || card.querySelector('.asset-delete-button') === null) return false;
    const edit = card.querySelector('.asset-edit-button');
    if (!edit) return false;
    edit.click();
    return true;
  })()`, 1200],
  // The Video Editor's Speed tab is its own tool: the preset row retimes the
  // whole clip in one click, and the summary, the band on the timeline, and
  // the request the render sends all read the same range. SubmitVideoEdit
  // answers a completed operation, so the Edits row names the speed edit at
  // once. 1x clears the ranges; the clip is put back to the rendered speed
  // before the close, which would otherwise raise the discard confirmation.
  ['video-speed-open', `__smoke.click('.editor-tool-selector button', 'Speed') && __smoke.waitFor('.video-speed-presets')`, 600],
  ['video-speed-preset', `__smoke.click('.video-speed-presets button', '2×') && __smoke.waitFor(() => document.querySelector('.video-timeline-range.speed') !== null)`, 600],
  ['video-speed-checked', `(() => {
    const summary = [...document.querySelectorAll('.video-inspector .video-framing-summary')].map((el) => el.textContent).join(' | ');
    const render = __smoke.find('.video-inspector button.editor-generate');
    return summary.includes('Renders 0:03.0') && summary.includes('2× whole clip') && summary.includes('Whole clip')
      && document.querySelectorAll('.video-timeline-range.speed').length === 1
      && __smoke.find('.video-speed-presets button.active')?.textContent === '2×'
      && render !== null && !render.disabled && render.textContent === 'Change speed';
  })()`, 600],
  ['video-speed-render', `__smoke.click('.video-inspector button.editor-generate', 'Change speed')`, 1200],
  ['video-speed-sent', `(() => {
    const req = window.__atelier.lastVideoEdit;
    const row = __smoke.find('.editor-op-title');
    return !!req && req.trim === undefined && req.reframe === undefined && req.speed.version === 1 && req.speed.source.durationSeconds === 6
      && JSON.stringify(req.speed.ranges) === JSON.stringify([{startSeconds: 0, endSeconds: 6, speed: 2}])
      && row !== null && row.textContent.startsWith('Speed · 2× whole clip · renders 3.0s');
  })()`, 800],
  ['video-speed-normal', `__smoke.click('.video-speed-presets button', '1×') && __smoke.waitFor(() => document.querySelector('.video-timeline-range.speed') === null)`, 600],
  ['video-speed-cleared', `(() => {
    const summary = [...document.querySelectorAll('.video-inspector .video-framing-summary')].map((el) => el.textContent).join(' | ');
    const render = __smoke.find('.video-inspector button.editor-generate');
    return summary.includes('Renders 0:06.0') && summary.includes('Normal speed') && render !== null && render.disabled;
  })()`, 400],
  ['video-speed-restored', `__smoke.click('.video-speed-presets button', '2×') && __smoke.waitFor(() => document.querySelector('.video-timeline-range.speed') !== null)`, 600],
  // A band's edge resizes its range: dragging the left edge a quarter of the
  // way in leaves about the first 1.5s at normal speed (the pointer math is
  // exact to the millisecond, 1.503s here), and the selection follows the
  // dragged range. Undo (the editor's Cmd+Z) returns the rendered whole-clip
  // range, so the close that follows has nothing to confirm.
  ['video-speed-edge-drag', `__smoke.drag('.video-timeline-range.speed', undefined, 0, 0.25) && __smoke.waitFor(() => /2× from 1\\.5\\d*s to 6s/.test(document.querySelector('.video-inspector')?.textContent || ''))`, 800],
  ['video-speed-drag-checked', `(() => {
    const inspector = document.querySelector('.video-inspector');
    return inspector !== null && inspector.textContent.includes('Range 1 of 1')
      && __smoke.find('.video-speed-presets button.active')?.textContent === '2×'
      && document.querySelector('.video-timeline-range.speed.selected') !== null;
  })()`, 400],
  ['video-speed-undo', `__smoke.undo() && __smoke.waitFor(() => document.querySelector('.video-inspector')?.textContent.includes('2× whole clip'))`, 600],
  ['library-upload-editor-close', `document.querySelector('.video-editor') !== null && __smoke.click('button[aria-label="Close editor"]')`, 800],
  // Renaming a chat, from each listing a row is drawn from. A project chat's
  // row is rendered only from useLibraries' cached listing — the standalone
  // list filters project chats out — so a save that patched that list alone
  // left this row on its old title until something refreshed the tree: the
  // rename showed only after a relaunch, though the record was written all
  // along. The stub records what was asked and answers the way Go does, with
  // the title's inner whitespace collapsed; the row reads that answer, which
  // is what proves the backend's summary reached this listing too. Each row
  // is reached by its position and each check reads only its own chat's
  // asks, so a row left unrenamed fails at the step that checks it and
  // nowhere later. The session leaves both chats renamed: a later step finds
  // them as 'Final poster' and 'Storyboard ideas, revised'.
  ['rename-project-open', `__smoke.renameEditor('.project-conversations', true)`, 300],
  ['rename-project-sent', `__smoke.type('.project-conversations .history-item input', 'Final   poster') && __smoke.key('.project-conversations .history-item input', 'Enter')`, 600],
  ['rename-project-checked', `(() => {
    const row = document.querySelector('.project-conversations .history-open span')?.textContent;
    const asked = JSON.stringify(window.__atelier.renames.filter((ask) => ask.id === 'conv_beta'));
    return row === 'Final poster' && asked === '[{"id":"conv_beta","title":"Final   poster"}]';
  })()`, 200],
  // A refused save puts the previous title back in the same row and reports
  // the failure. The error toast never auto-dismisses, so it is dismissed in
  // the step that checks it.
  ['rename-project-refused-open', `__smoke.renameEditor('.project-conversations', true)`, 300],
  ['rename-project-refused-sent', `__smoke.type('.project-conversations .history-item input', 'FAIL nope') && __smoke.key('.project-conversations .history-item input', 'Enter')`, 600],
  ['rename-project-refused-checked', `(() => {
    const row = document.querySelector('.project-conversations .history-open span')?.textContent;
    const asked = window.__atelier.renames.filter((ask) => ask.id === 'conv_beta');
    const refused = row === 'Final poster' && asked.length === 2 && asked[1].title === 'FAIL nope'
      && __smoke.find('.toast-error strong')?.textContent === "Couldn't rename the conversation";
    return __smoke.dismissToasts() && refused;
  })()`, 200],
  // The standalone list's row, through the double-click that opens the same
  // editor. It reads this hook's own listing, and keeps doing so, while the
  // project listing holds its renamed row across the save.
  ['rename-chat-open', `__smoke.renameEditor('.chats-body')`, 300],
  ['rename-chat-sent', `__smoke.type('.chats-body .history-item input', 'Storyboard ideas, revised') && __smoke.key('.chats-body .history-item input', 'Enter')`, 600],
  ['rename-chat-checked', `(() => {
    const row = document.querySelector('.chats-body .history-open span')?.textContent;
    const asked = JSON.stringify(window.__atelier.renames.filter((ask) => ask.id === 'conv_alpha'));
    return row === 'Storyboard ideas, revised' && asked === '[{"id":"conv_alpha","title":"Storyboard ideas, revised"}]'
      && document.querySelector('.project-conversations .history-open span')?.textContent === 'Final poster';
  })()`, 200],
  ['search', `__smoke.click('[aria-label="Search chats"]') && new Promise((resolve) => setTimeout(() => resolve(__smoke.type('[aria-label="Search conversation history"]', 'poster')), 200))`, 1200],
  ['settings-providers', `__smoke.click('.settings-button')`, 1500],
  ['settings-models', `__smoke.click('button[aria-selected]', 'Models')`, 1200],
  ['settings-tools', `__smoke.click('button[aria-selected]', 'Tools')`, 1000],
  // The Tools tab lists the tool packs on disk — each with its scope, file,
  // and command — and names a file's load error instead of leaving it out.
  ['settings-tool-packs', `(() => {
    const section = __smoke.find('.tool-packs-heading')?.closest('.settings-section');
    if (!section) return false;
    const text = section.textContent.replace(/\\s+/g, ' ');
    return text.includes('~/.atelier/tools') && text.includes('~/work/.atelier/tools')
      && text.includes('notify Send a notification')
      && text.includes('global · ~/.atelier/tools/notify.json → ~/.atelier/tools/notify.sh')
      && text.includes('~/work/.atelier/tools/broken.json — not a tool pack: json: unknown field "params"');
  })()`, 600],
  ['settings-general', `__smoke.click('button[aria-selected]', 'General')`, 1000],
  // A harness tool that created a library and a project (create_library)
  // reports it on atelier:libraries-changed. The tree re-reads the listing
  // and reveals the new library the moment the event lands — expanded, the
  // project under it — rather than at the end of the turn. Settings is left
  // first and the chat search (open since the search step, which hides the
  // Libraries section) is dismissed with Escape so the tree is on screen; the
  // emitting step marks the stub's read counter so the next one can prove the
  // re-read happened after the event.
  ['libraries-tool-back', `__smoke.click('.back-button')`, 1000],
  ['libraries-tool-search-closed', `__smoke.key('[aria-label="Search conversation history"]', 'Escape')`, 600],
  ['libraries-tool-created', `(() => {
    window.__atelier.libraryEventMark = window.__atelier.libraryReads || 0;
    window.__atelier.addLibrary({
      id: 'lib_2', name: 'Films', createdAt: '2026-11-06T10:00:00Z', updatedAt: '2026-11-06T10:00:00Z',
      projects: [{id: 'proj_2', libraryId: 'lib_2', name: 'Horror', notes: '', createdAt: '2026-11-06T10:00:00Z', updatedAt: '2026-11-06T10:00:00Z'}],
    });
    window.__atelier.emit('atelier:libraries-changed', {op: 'created', libraryId: 'lib_2', projectId: 'proj_2'});
    return true;
  })()`, 400],
  ['libraries-tool-revealed', `(() => {
    const library = __smoke.find('.library-row.open .container-open', 'Films');
    const project = library ? library.closest('.library-item')?.querySelector('.project-row.open .container-open') : null;
    const reread = (window.__atelier.libraryReads || 0) > window.__atelier.libraryEventMark;
    return !!project && project.textContent.includes('Horror') && reread;
  })()`, 600],
];

// Installed on every document (it survives vite's dependency-optimization
// reload). type() goes through the native value setter so React sees a real
// input event — and on a CONTROLLED input that event's update is committed
// before the dispatch returns (React flushes sync work at the end of an event
// that touched a controlled component, to restore its value), so key() in the
// same step sees the typed value. An ordinary click commits only in a
// microtask, which is why a step waits for what a click opened.
const IN_PAGE_HELPERS = `window.__smoke = {
  find(selector, text) {
    return [...document.querySelectorAll(selector)].find((el) => text === undefined || el.textContent.trim() === text || el.textContent.includes(text)) || null;
  },
  click(selector, text) { const el = this.find(selector, text); if (!el) return false; el.click(); return true; },
  type(selector, value) {
    const el = this.find(selector);
    if (!el) return false;
    const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    el.focus();
    Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, value);
    el.setSelectionRange(value.length, value.length);
    el.dispatchEvent(new Event('input', {bubbles: true}));
    return true;
  },
  key(selector, key) {
    const el = this.find(selector);
    if (!el) return false;
    el.dispatchEvent(new KeyboardEvent('keydown', {key, bubbles: true, cancelable: true}));
    return true;
  },
  // press() is a pointer press-and-release at the element's center — the
  // composer's timeline items select on pointerdown, not click. The release
  // waits a beat so the drag's window listeners are attached to hear it.
  press(selector, text) {
    const el = this.find(selector, text);
    if (!el) return Promise.resolve(false);
    const rect = el.getBoundingClientRect();
    const at = {bubbles: true, cancelable: true, button: 0, pointerId: 1, clientX: rect.left + rect.width / 2, clientY: rect.top + rect.height / 2};
    el.dispatchEvent(new PointerEvent('pointerdown', at));
    return new Promise((resolve) => setTimeout(() => {
      window.dispatchEvent(new PointerEvent('pointerup', at));
      setTimeout(() => resolve(true), 200);
    }, 50));
  },
  // undo() is the composer's Cmd+Z, which listens on window and ignores
  // keystrokes aimed at form controls.
  undo() {
    document.body.dispatchEvent(new KeyboardEvent('keydown', {key: 'z', metaKey: true, bubbles: true, cancelable: true}));
    return true;
  },
  // drag() is a pointer press, two moves, and a release over ONE element, at
  // fractions of its width — the video Speed tab's range bands resize and
  // slide through their own pointer handlers. A synthetic pointer has no
  // active pointer to capture, so every event is delivered to the element
  // itself; the handler tolerates the failed capture.
  drag(selector, text, fromRatio, toRatio) {
    const el = this.find(selector, text);
    if (!el) return false;
    const rect = el.getBoundingClientRect();
    const at = (ratio) => ({bubbles: true, cancelable: true, button: 0, buttons: 1, pointerId: 1, clientX: rect.left + rect.width * ratio, clientY: rect.top + rect.height / 2});
    el.dispatchEvent(new PointerEvent('pointerdown', at(fromRatio)));
    el.dispatchEvent(new PointerEvent('pointermove', at((fromRatio + toRatio) / 2)));
    el.dispatchEvent(new PointerEvent('pointermove', at(toRatio)));
    el.dispatchEvent(new PointerEvent('pointerup', at(toRatio)));
    return true;
  },
  // select() picks an option in the first <select> offering it, through the
  // native value setter so React sees a real change event.
  select(selector, value) {
    const el = [...document.querySelectorAll(selector)].find((candidate) => [...candidate.options].some((option) => option.value === value));
    if (!el) return false;
    Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value').set.call(el, value);
    el.dispatchEvent(new Event('change', {bubbles: true}));
    return true;
  },
  // staged() reports whether the composer's stage plays the given render.
  staged(id) {
    return (document.querySelector('.composition-preview')?.getAttribute('src') || '').includes('/' + id + '.');
  },
  // completeRender replays the backend's completion event for the newest
  // submitted composition render, echoing its preview key and auto flag as
  // Go does.
  completeRender() {
    const req = window.__atelier.lastRender;
    if (!req) return false;
    const id = window.__atelier.lastRenderId;
    return window.__atelier.emit('atelier:composition-op', {
      id, mode: req.mode || 'preview', conversationId: req.conversationId, status: 'completed', progress: 1, notices: [],
      resultUrl: '/atelier-artifact/tmp/atelier-composition-previews/' + id + '.mp4', outputSeconds: 10, width: 1280, height: 720, fps: 30,
      audioOnly: false, includeAudio: true, previewKey: req.previewKey, auto: !!req.auto, startedAt: '2026-11-04T10:00:00Z', updatedAt: '2026-11-04T10:00:00Z',
    }) > 0;
  },
  // openAudioMix() opens ＋ Audio on the seeded mix and resolves once the
  // composer's timeline has been measured. A track mounts at the scale floor
  // and takes its width from a ResizeObserver on the next frame; a snapshot
  // taken before that frame (seen once) would diff against a measured one,
  // so the step waits for it — capped, and false if the editor never shows
  // up measured.
  openAudioMix() {
    window.__atelier.seed = 'audio';
    if (!this.click('button[aria-label="New audio mix"]')) return Promise.resolve(false);
    const deadline = performance.now() + 5000;
    return new Promise((resolve) => {
      const check = () => {
        const track = document.querySelector('.composition-lane-track');
        const scroller = document.querySelector('.composition-lane-scroll');
        // Measured is the observer's own arithmetic read back: above the
        // floor, the track's width is the viewport the scroller offers it.
        const measured = !!track && !!scroller && Math.abs(parseFloat(track.style.width) - Math.max(0, scroller.clientWidth - track.offsetLeft)) <= 1;
        if (measured) return resolve(true);
        if (performance.now() > deadline) return resolve(false);
        setTimeout(check, 20);
      };
      check();
    });
  },
  // completeExport() replays an EXPORT's completion for the newest submitted
  // render as Go does for an audio-only mix: audioOnly, the aud_ artifact it
  // adopted into the conversation, and that artifact's M4A as its result.
  completeExport() {
    const req = window.__atelier.lastRender;
    if (!req || req.mode !== 'export') return false;
    const id = window.__atelier.lastRenderId;
    return window.__atelier.emit('atelier:composition-op', {
      id, mode: 'export', conversationId: req.conversationId, status: 'completed', progress: 1, notices: [],
      resultUrl: '/atelier-artifact/conv_alpha/aud_93f515c0ffee1234.m4a', exportArtifactId: 'aud_93f515c0ffee1234',
      outputSeconds: 8.5, audioOnly: true, includeAudio: true, startedAt: '2026-11-04T10:00:00Z', updatedAt: '2026-11-04T10:00:00Z',
    }) > 0;
  },
  // downloadExport() presses the Edits row's Download and reports the save
  // bindings the click reached, each with its request — a binding is invoked
  // inside the click handler, so the record is complete when click() returns.
  // It also dismisses the toast the export's completion raised, so no later
  // snapshot depends on when that toast's 6s lifetime ends; toasted says
  // whether it was there.
  downloadExport() {
    const record = window.__atelier;
    const calledFrom = record.calls.length;
    const savedFrom = record.saves.length;
    if (!this.click('.editor-op-actions button', 'Download')) return null;
    const toast = this.find('.toast', 'Exported to the conversation');
    if (toast) toast.querySelector('.toast-dismiss')?.click();
    return {called: record.calls.slice(calledFrom), saved: record.saves.slice(savedFrom), toasted: !!toast};
  },
  // waitFor() resolves true once the test holds — a selector, or a function —
  // polling to the deadline, and false if it never does. React commits what a
  // click opened only after the click returns, so a step that acts on it
  // waits for it instead of guessing at a settle delay.
  waitFor(test, timeoutMs = 5000) {
    const holds = typeof test === 'function' ? test : () => document.querySelector(test) !== null;
    return new Promise((resolve) => {
      const started = performance.now();
      (function poll() {
        if (holds()) return resolve(true);
        if (performance.now() - started > timeoutMs) return resolve(false);
        setTimeout(poll, 25);
      })();
    });
  },
  // scrolledQuiescent() resolves true once quietMs has passed with no scroll
  // event anywhere in the document. The transcript follows a change with a
  // SMOOTH scroll that keeps firing them for a while after a view returns, and
  // a ⋮ menu closes on any scroll (it listens at window, captured), so a step
  // that opens one waits for the scrolling to stop instead of opening into it
  // and watching the menu vanish. It is always true.
  scrolledQuiescent(quietMs = 150) {
    return new Promise((resolve) => {
      let last = performance.now();
      const onScroll = () => { last = performance.now(); };
      window.addEventListener('scroll', onScroll, true);
      (function poll() {
        if (performance.now() - last >= quietMs) {
          window.removeEventListener('scroll', onScroll, true);
          return resolve(true);
        }
        setTimeout(poll, 25);
      })();
    });
  },
  // renameEditor() resolves true once a row's title editor is open in the
  // listing that selector holds — through the row's ⋮ menu's Rename, or
  // through the row's double-click — waiting for the document to stop
  // scrolling first (scrolledQuiescent) and for each click's commit.
  async renameEditor(listing, throughMenu = false) {
    await this.scrolledQuiescent();
    if (throughMenu) {
      if (!this.click(listing + ' button[aria-label^="More actions for"]') || !await this.waitFor('.history-menu.anchored')) return false;
      if (!this.click('.history-menu button', 'Rename')) return false;
    } else {
      const row = this.find(listing + ' .history-open');
      if (!row) return false;
      row.dispatchEvent(new MouseEvent('dblclick', {bubbles: true, cancelable: true}));
    }
    return this.waitFor(listing + ' .history-item input');
  },
  // captioned() is the control whose caption — a leaf <span> or <label>
  // reading exactly the caption, or starting with it — sits in the same label
  // or .comic-field (or that a <label for> names), inside scope. The comic dialogs and inspector caption
  // their controls this way rather than by id.
  captioned(caption, scope) {
    const root = scope ? document.querySelector(scope) : document;
    if (!root) return null;
    const captions = [...root.querySelectorAll('span, label')].filter((el) => el.children.length === 0 && el.textContent.trim().startsWith(caption));
    const exact = captions.find((el) => el.textContent.trim() === caption) || captions[0];
    if (!exact) return null;
    // A label that names its control (a caption in a label row, beside an
    // InfoHint) points at it; any other caption holds or sits beside it.
    if (exact instanceof HTMLLabelElement && exact.htmlFor) return document.getElementById(exact.htmlFor);
    return exact.closest('label, .comic-field')?.querySelector('input, textarea, select');
  },
  // field() types into (or picks in) the captioned control through the native
  // value setter, so React sees a real input or change event.
  field(caption, value, scope) {
    const el = this.captioned(caption, scope);
    if (!el) return false;
    const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : el instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
    el.focus();
    Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, value);
    el.dispatchEvent(new Event(el instanceof HTMLSelectElement ? 'change' : 'input', {bubbles: true}));
    return true;
  },
  fieldValue(caption, scope) {
    return this.captioned(caption, scope)?.value ?? null;
  },
  // check() brings the captioned checkbox or radio to wanted (true by
  // default) — a click only when it differs. Its result says the control was
  // found, not that it reached the state: React restores a controlled input
  // to its committed value after the click and applies the new one with the
  // re-render, so a step that depends on the state waits for it.
  check(caption, wanted = true, scope) {
    const el = this.captioned(caption, scope);
    if (!el) return false;
    if (el.checked !== wanted) el.click();
    return true;
  },
  // dismissToasts() closes every toast on screen, so no later snapshot
  // depends on when a toast's 6s lifetime ends. It is always true: a step
  // that finds nothing to dismiss has still done its work.
  dismissToasts() {
    [...document.querySelectorAll('.toast .toast-dismiss')].forEach((button) => button.click());
    return true;
  },
  // completeComicExport() replays the publishing export's completion the way
  // Go reports it, an atelier:comic-export event, once the editor has handed
  // back every page: the job's status, what checked the book, and the files
  // it wrote — named for the formats and the folder the dialog sent.
  completeComicExport() {
    const job = window.__atelier.lastComicExport;
    if (!job || job.op.received !== job.op.total) return false;
    const base = job.request.baseName;
    const written = [
      ['epub', base + '.epub', 812345],
      ['pdf', base + '.pdf', 1204882],
      ['print', base + '-print-fronts.pdf', 904882],
      ['metadata', base + '-metadata.json', 640],
      ['description', base + '-description.md', 412],
      ['validation', base + '-validation.json', 1208],
    ].filter(([kind]) => job.request.formats.includes(kind === 'metadata' || kind === 'description' || kind === 'validation' ? 'metadata' : kind));
    const files = written.map(([kind, name, bytes]) => ({path: job.request.outputDir + '/' + name, kind, bytes}));
    const sidecars = job.request.formats.includes('metadata');
    const op = {
      ...job.op, status: 'completed', stage: 'publishing', done: job.op.total, files, updatedAt: '2026-11-04T10:00:00Z',
      validation: ['Built-in EPUB 3.3 check passed (' + job.op.total + ' pages)', ...(sidecars ? ['Bookstore metadata, description sheet, and validation report written'] : [])],
    };
    job.op = op;
    return window.__atelier.emit('atelier:comic-export', op) > 0;
  },
};`;

// Everything the runner creates is registered here and torn down in reverse —
// on success, on failure, and on Ctrl-C — so a run leaves no Chrome, no temp
// directories, and no git worktree behind. A teardown may be async (stopping
// Chrome, closing vite); each finishes before the next starts, so a process is
// gone before the directory it writes to is removed.
const cleanups = [];
async function cleanupAll() {
  while (cleanups.length) {
    try {
      await cleanups.pop()();
    } catch {
      // best effort: one failed teardown must not skip the rest
    }
  }
}
for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => {
    void cleanupAll().finally(() => process.exit(130));
  });
}
function tempDir(prefix) {
  const dir = mkdtempSync(join(tmpdir(), prefix));
  if (!keep || !prefix.startsWith('atelier-smoke-out')) {
    cleanups.push(() => rmSync(dir, {recursive: true, force: true, maxRetries: 5, retryDelay: 200}));
  }
  return dir;
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const freePort = () => new Promise((resolve, reject) => {
  const server = createNetServer();
  server.on('error', reject);
  server.listen(0, '127.0.0.1', () => {
    const {port} = server.address();
    server.close(() => resolve(port));
  });
});

// Missing artifact files and the favicon are expected without a backend; any
// other console error or exception fails the run.
const isExpectedNoise = (event) => event.kind === 'log.error'
  && /status of 404/.test(event.text)
  && /\/favicon\.ico|\/atelier-artifact\//.test(event.text);

// Message ids embed a fresh timestamp per request, so they differ between any
// two runs; they are normalized before comparing. So does the composer's
// save row, which prints the wall-clock time of the save.
const normalize = (html) => html
  .replace(/msg-assistant-chat-\d+-\w+/g, 'msg-assistant-chat-ID')
  .replace(/msg-user-\d+/g, 'msg-user-ID')
  .replace(/>([^<]*)→ attached to the conversation</g, '>TIME → attached to the conversation<')
  // The comic editor mints an id for everything the session adds to the book
  // (a page, a panel, a lettering element) and shows the front cover as a
  // rasterized thumbnail; neither may differ between two runs of the same
  // session. Its Edits rows print the wall clock like the composer's, under
  // other detail texts, so every Edits row's leading stamp is normalized —
  // scoped to those rows, so a timecode anywhere else still compares.
  .replace(/\b(cpg|pnl|txt)_[0-9a-f]{24}\b/g, '$1_ID')
  .replace(/(class="editor-op-sub"[^>]*>)[^<]*?→ /g, '$1TIME → ')
  .replace(/data:image\/png;base64,[A-Za-z0-9+/=]+/g, 'data:image/png;base64,PNG');

async function runSession(label, root, outDir) {
  const port = await freePort();
  const server = await createViteServer({
    root,
    configFile: false,
    logLevel: 'error',
    cacheDir: tempDir('atelier-smoke-vite-'),
    plugins: [react(), {
      name: 'atelier-smoke-stubs',
      transformIndexHtml: () => [{tag: 'script', children: readFileSync(join(here, 'stubs.js'), 'utf8'), injectTo: 'head-prepend'}],
      // The staging upload route Wails' asset handler serves in the real app.
      // Each slice answers 204 a quarter second after its body lands, so the
      // staging-enter step can press Enter while a 25MiB clip is still
      // uploading (two slices).
      configureServer(server) {
        server.middlewares.use((request, response, next) => {
          if (request.method !== 'POST' || !request.url.startsWith('/atelier-media-upload/')) {
            next();
            return;
          }
          request.resume();
          request.on('end', () => setTimeout(() => {
            response.statusCode = 204;
            response.end();
          }, 250));
        });
      },
    }],
    // fs.strict off: a baseline worktree's node_modules is a symlink outside its root.
    server: {port, strictPort: true, host: '127.0.0.1', fs: {strict: false}},
  });
  await server.listen();
  cleanups.push(() => void server.close());

  const chromePort = await freePort();
  const chrome = spawn(CHROME, [
    '--headless=new', `--remote-debugging-port=${chromePort}`, `--user-data-dir=${tempDir('atelier-smoke-chrome-')}`,
    '--no-first-run', '--no-default-browser-check', '--disable-extensions', '--window-size=1440,900',
    ...(process.platform === 'linux' ? ['--no-sandbox'] : []),
    'about:blank',
  ], {stdio: 'ignore'});
  // chrome.kill() sends SIGTERM and returns immediately; Chrome keeps writing
  // its profile while it shuts down, so its teardown waits for the process to
  // exit (SIGKILL after 5s) before the profile's own cleanup runs.
  cleanups.push(() => new Promise((resolve) => {
    if (chrome.exitCode !== null || chrome.signalCode !== null) {
      resolve();
      return;
    }
    const force = setTimeout(() => chrome.kill('SIGKILL'), 5000);
    chrome.once('exit', () => {
      clearTimeout(force);
      resolve();
    });
    chrome.kill();
  }));

  let target = null;
  for (let attempt = 0; attempt < 75 && !target; attempt++) {
    await sleep(200);
    try {
      const pages = await (await fetch(`http://127.0.0.1:${chromePort}/json/list`)).json();
      target = pages.find((page) => page.type === 'page') ?? null;
    } catch {
      // Chrome is still starting
    }
  }
  if (!target) {
    throw new Error(`${label}: Chrome did not open a DevTools endpoint`);
  }

  const ws = new WebSocket(target.webSocketDebuggerUrl);
  await new Promise((resolve, reject) => {
    ws.addEventListener('open', resolve, {once: true});
    ws.addEventListener('error', () => reject(new Error(`${label}: DevTools socket failed`)), {once: true});
  });
  cleanups.push(() => ws.close());
  let nextID = 0;
  const pending = new Map();
  const events = [];
  let step = 'load';
  ws.addEventListener('message', (message) => {
    const data = JSON.parse(message.data);
    if (data.id !== undefined) {
      pending.get(data.id)?.(data);
      pending.delete(data.id);
      return;
    }
    if (data.method === 'Runtime.exceptionThrown') {
      const details = data.params.exceptionDetails;
      events.push({step, kind: 'exception', text: details.exception?.description || details.text});
    } else if (data.method === 'Runtime.consoleAPICalled' && ['error', 'assert'].includes(data.params.type)) {
      events.push({step, kind: `console.${data.params.type}`, text: data.params.args.map((arg) => arg.value ?? arg.description ?? '').join(' ')});
    } else if (data.method === 'Log.entryAdded' && data.params.entry.level === 'error') {
      events.push({step, kind: 'log.error', text: `${data.params.entry.text} ${data.params.entry.url || ''}`.trim()});
    }
  });
  const send = (method, params = {}) => new Promise((resolve) => {
    const id = ++nextID;
    pending.set(id, resolve);
    ws.send(JSON.stringify({id, method, params}));
  });
  const evaluate = async (expression) => {
    const reply = await send('Runtime.evaluate', {expression, awaitPromise: true, returnByValue: true});
    if (reply.result?.exceptionDetails) {
      events.push({step, kind: 'exception', text: reply.result.exceptionDetails.exception?.description || 'evaluate failed'});
      return undefined;
    }
    return reply.result?.result?.value;
  };
  const appMounted = async () => {
    for (let attempt = 0; attempt < 100; attempt++) {
      if (await evaluate(`!!document.querySelector('.settings-button')`)) {
        return true;
      }
      await sleep(200);
    }
    return false;
  };

  await send('Runtime.enable');
  await send('Log.enable');
  await send('Page.enable');
  // A cold vite cache optimizes dependencies on first load and then reloads
  // the page; warm it up once, then load again for the measured session.
  await send('Page.navigate', {url: `http://127.0.0.1:${port}/`});
  await appMounted();
  await sleep(3000);
  events.length = 0;
  await send('Page.addScriptToEvaluateOnNewDocument', {source: IN_PAGE_HELPERS});
  await send('Page.navigate', {url: `http://127.0.0.1:${port}/`});
  if (!(await appMounted())) {
    events.push({step, kind: 'harness', text: 'the app never mounted'});
  }
  await sleep(2500);

  const report = {steps: {}, events};
  for (const [name, expression, settleMs] of SCENARIO) {
    step = name;
    const result = await evaluate(expression);
    await sleep(settleMs);
    const html = await evaluate(`document.getElementById('root')?.innerHTML ?? ''`);
    writeFileSync(join(outDir, `${name}.html`), `${String(html).replace(/></g, '>\n<')}\n`);
    report.steps[name] = {actionOk: Boolean(result), calls: (await evaluate('window.__atelier.calls.splice(0)')) ?? []};
  }
  writeFileSync(join(outDir, 'report.json'), `${JSON.stringify(report, null, 2)}\n`);
  return report;
}

// Line diff over two snapshots (LCS; a snapshot is a few hundred lines).
function lineDiff(a, b) {
  const n = a.length;
  const m = b.length;
  if (n * m > 25_000_000) {
    return [`(snapshots too large to diff: ${n} vs ${m} lines)`];
  }
  const lcs = Array.from({length: n + 1}, () => new Uint32Array(m + 1));
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      lcs[i][j] = a[i] === b[j] ? lcs[i + 1][j + 1] + 1 : Math.max(lcs[i + 1][j], lcs[i][j + 1]);
    }
  }
  const out = [];
  let i = 0;
  let j = 0;
  while (i < n || j < m) {
    if (i < n && j < m && a[i] === b[j]) {
      i += 1;
      j += 1;
    } else if (j < m && (i === n || lcs[i][j + 1] >= lcs[i + 1][j])) {
      out.push(`+ ${b[j++]}`);
    } else {
      out.push(`- ${a[i++]}`);
    }
  }
  return out;
}

// Problems with one run on its own: failed actions and unexpected errors.
function runProblems(label, report) {
  const problems = [];
  for (const [name] of SCENARIO) {
    if (!report.steps[name]?.actionOk) {
      problems.push(`${label} ${name}: the step's action found nothing to act on`);
    }
  }
  for (const event of report.events.filter((e) => !isExpectedNoise(e))) {
    problems.push(`${label} ${event.step}: ${event.kind}: ${String(event.text).split('\n')[0].slice(0, 240)}`);
  }
  return problems;
}

// Steps whose binding calls may compare as a multiset instead of a sequence,
// with the reason. Order stays meaningful everywhere else: most call orders
// ARE behavior (a save before the fetch that reads it). An entry must name the
// independent reads whose relative order cannot change anything.
const CALL_ORDER_FLEX = {
  // On a turn finishing, three refreshes fire: the conversation list (a call
  // from the chunk listener), the libraries tree, and the assets panel (effect
  // callbacks, so their order is hook-call order). The libraries tree and the
  // assets listings are independent read-only fetches; useAssets' effects
  // register after useLibraries' since its library scope derives from
  // useLibraries' libraryIDForProject, so the two listings may swap relative
  // to main. Which responds first changes nothing either renders from.
  'stream-done': 'independent read-only refreshes (assets panel vs libraries tree)',
};

function compareRuns(baseDir, base, headDir, head) {
  const problems = [];
  let identical = 0;
  for (const [name] of SCENARIO) {
    const baseCalls = base.steps[name].calls;
    const headCalls = head.steps[name].calls;
    const callsSame = JSON.stringify(baseCalls) === JSON.stringify(headCalls)
      || (name in CALL_ORDER_FLEX && JSON.stringify([...baseCalls].sort()) === JSON.stringify([...headCalls].sort()));
    if (!callsSame) {
      problems.push(`${name}: backend calls differ\n    baseline: ${baseCalls.join(', ') || '(none)'}\n    head:     ${headCalls.join(', ') || '(none)'}`);
    }
    const diff = lineDiff(
      normalize(readFileSync(join(baseDir, `${name}.html`), 'utf8')).split('\n'),
      normalize(readFileSync(join(headDir, `${name}.html`), 'utf8')).split('\n'),
    );
    if (diff.length) {
      const shown = diff.slice(0, 16).map((line) => `    ${line.slice(0, 220)}`);
      if (diff.length > 16) {
        shown.push(`    … ${diff.length - 16} more changed lines`);
      }
      problems.push(`${name}: DOM differs (- baseline, + head)\n${shown.join('\n')}`);
    }
    if (callsSame && !diff.length) {
      identical += 1;
    }
  }
  return {identical, problems};
}

async function main() {
  const headDir = tempDir('atelier-smoke-out-head-');
  console.log('smoke: running the session against the working tree');
  const head = await runSession('head', frontendRoot, headDir);
  const problems = runProblems('head', head);
  console.log(`smoke: head — ${SCENARIO.length} steps, actions ${SCENARIO.map(([name]) => head.steps[name].actionOk ? '+' : '-').join('')}`);

  if (baselineRef) {
    const worktree = join(tempDir('atelier-smoke-worktree-'), 'atelier');
    execFileSync('git', ['worktree', 'add', '--detach', worktree, baselineRef], {cwd: repoRoot, stdio: 'pipe'});
    cleanups.push(() => execFileSync('git', ['worktree', 'remove', '--force', worktree], {cwd: repoRoot, stdio: 'pipe'}));
    // The worktree borrows this checkout's node_modules through a symlink. It
    // is unlinked before the worktree is removed (cleanups run in reverse), so
    // the removal can never reach through it into the real install.
    const modulesLink = join(worktree, 'frontend', 'node_modules');
    symlinkSync(join(frontendRoot, 'node_modules'), modulesLink, 'dir');
    cleanups.push(() => unlinkSync(modulesLink));
    const baseDir = tempDir('atelier-smoke-out-baseline-');
    console.log(`smoke: running the session against ${baselineRef}`);
    const base = await runSession('baseline', join(worktree, 'frontend'), baseDir);
    console.log(`smoke: baseline — ${SCENARIO.length} steps, actions ${SCENARIO.map(([name]) => base.steps[name].actionOk ? '+' : '-').join('')}`);
    problems.push(...runProblems('baseline', base));
    const comparison = compareRuns(baseDir, base, headDir, head);
    problems.push(...comparison.problems);
    if (!problems.length) {
      console.log(`smoke: PASS — all ${SCENARIO.length} steps match ${baselineRef} (DOM and backend calls), no errors`);
    }
    if (keep) {
      console.log(`smoke: kept ${headDir} and ${baseDir}`);
    }
  } else {
    if (!problems.length) {
      console.log(`smoke: PASS — ${SCENARIO.length} steps, no errors`);
    }
    if (keep) {
      console.log(`smoke: kept ${headDir}`);
    }
  }

  if (problems.length) {
    console.error(`smoke: FAIL — ${problems.length} problem(s):`);
    for (const problem of problems) {
      console.error(`  ${problem}`);
    }
    process.exitCode = 1;
  }
}

try {
  await main();
} catch (error) {
  console.error(`smoke: ${error instanceof Error ? error.stack : error}`);
  process.exitCode = 2;
} finally {
  await cleanupAll();
}
// vite keeps file watchers and sockets open past server.close(); exit
// explicitly so a finished run never hangs.
process.exit(process.exitCode ?? 0);

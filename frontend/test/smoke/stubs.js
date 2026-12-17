// Injected ahead of the app: fake Wails bindings and runtime over a small,
// fixed workspace, so the frontend boots with no Go backend — no config
// read, no keychain, no network. Every binding call is recorded in order;
// event listeners are recorded so the runner can replay backend events.
//
// The fake data is the contract the session depends on: conv_alpha's history
// carries an image, a transcript, a markdown document, and a completed run
// with media usage (so the usage tables, chips, and panels all render), the
// markdown chip resolves through ResolveMarkdownEditSource so the editor
// opens, the composer seeds a two-clip draft whose renders the runner
// completes by replaying atelier:composition-op (or, for ＋ Audio, a
// one-segment audio mix the session exports and downloads), and the search
// returns the wire shape ({conversation, titleMatched, matches}), the composer
// seeds a two-clip draft whose renders the runner completes by replaying
// atelier:composition-op (or, for ＋ Audio, a one-segment audio mix the session
// exports and downloads), and the comic editor opens on the blank draft
// SeedComic builds, with the conversation's image to add to its art tray and
// one saved publishing profile. Extend a fixture when the session grows a step
// that needs it.
(() => {
  const at = (day) => `2026-11-0${day}T10:00:00Z`;
  const conversations = [
    {id: 'conv_alpha', kind: 'chat', title: 'Storyboard ideas', createdAt: at(1), updatedAt: at(3), turnCount: 4, artifactCount: 2},
    {id: 'conv_beta', kind: 'chat', title: 'Poster draft', createdAt: at(1), updatedAt: at(2), turnCount: 2, artifactCount: 0, projectId: 'proj_1'},
  ];
  const libraries = [{
    id: 'lib_1', name: 'Studio', createdAt: at(1), updatedAt: at(1),
    projects: [{id: 'proj_1', libraryId: 'lib_1', name: 'Campaign', notes: 'Render video at 9:16.', createdAt: at(1), updatedAt: at(1)}],
  }];
  // The Tools tab's tool-pack report, in the shape Go builds it: the two
  // roots, one pack that loads, and one file that does not — the listing
  // names the loader's reason beside the file instead of leaving it missing.
  const toolPacks = {
    roots: ['/Users/ana/.atelier/tools', '/Users/ana/work/.atelier/tools'],
    tools: [
      {name: 'notify', title: 'Send a notification', path: '/Users/ana/.atelier/tools/notify.json', scope: 'global', command: '/Users/ana/.atelier/tools/notify.sh'},
      {path: '/Users/ana/work/.atelier/tools/broken.json', scope: 'workspace', error: 'not a tool pack: json: unknown field "params"'},
    ],
  };
  // One saved comic revision and one saved composition join the image: both
  // are @-mentionable (their cards carry the reference button and the typed
  // menu lists each under its own glyph).
  const assets = [
    {id: 'img_0123456789abcdef', conversationId: 'conv_alpha', kind: 'image', mimeType: 'image/png', url: '/atelier-artifact/conv_alpha/img_0123456789abcdef.png', width: 1024, height: 1024, originTurnId: 'turn_000002', role: 'assistant', createdAt: at(2)},
    {id: 'cbc_89abcdef01234567', conversationId: 'conv_alpha', kind: 'comic', mimeType: 'application/json', url: '/atelier-artifact/conv_alpha/cbc_89abcdef01234567.json', originTurnId: 'turn_000004', role: 'assistant', createdAt: at(4)},
    {id: 'cmp_456789abcdef0123', conversationId: 'conv_alpha', kind: 'composition', mimeType: 'application/json', url: '/atelier-artifact/conv_alpha/cmp_456789abcdef0123.json', originTurnId: 'turn_000004', role: 'assistant', createdAt: at(4)},
  ];
  const libraryAssets = [
    {id: 'ast_0123456789abcdef', name: 'clip.mp4', conversationId: 'conv_beta', conversationTitle: 'Poster draft', kind: 'video', mimeType: 'video/mp4', url: '/atelier-artifact/lib_1/assets/ast_0123456789abcdef.mp4', originTurnId: '', role: 'upload', createdAt: at(3)},
  ];
  // The comic editor's world. ＋ New comic opens the draft Go's seedComicDoc
  // builds — one blank page in the comic format, nothing in the art tray, no
  // publication metadata — and the conversation's image measures through
  // ResolveComicMedia the way the tray's picker and the dialogs' image grid
  // resolve it. One publishing profile is saved, so Book Details has one to
  // fill from and the session can rename, save, and delete it. The ids are
  // fixed because the session's snapshots show them; the editor's own ids
  // (the page, the panel, the lettering it adds) are minted at random and
  // the runner normalizes them.
  const comicImage = (id) => ({artifactId: id, conversationId: 'conv_alpha', path: `/Users/ana/.atelier/history/conv_alpha/${id}.png`, mimeType: 'image/png', kind: 'image', width: 1024, height: 1024});
  const comicSeedDoc = {
    schemaVersion: 3, name: 'Untitled comic',
    pages: [{id: 'cpg_0123456789abcdef01234567', panels: [], texts: []}],
    unplaced: [],
    style: {gutter: 0.02, border: 0.004},
  };
  const comicProfiles = [{
    id: 'cpr_0123456789abcdef01234567', name: 'Northlight Press', updatedAt: at(2),
    publisher: {name: 'Northlight Press', website: 'https://northlight.example', about: 'A small press for dusk stories.'},
    creators: [{id: 'cpc_0123456789abcdef01234567', name: 'Ada Lovelace', role: 'author', bio: 'Writes science-fiction comics in Edinburgh.', website: 'https://ada.example', portrait: comicImage('img_0123456789abcdef')}],
    characters: [{id: 'cch_0123456789abcdef01234567', name: 'Runner', bio: 'The runner who finds the door.', portrait: comicImage('img_0123456789abcdef')}],
    book: {series: 'Starlight', language: 'en', readingDirection: 'ltr', ageRange: 'Teen', copyright: '© {year} Ada Lovelace', keywords: 'runner, dusk', aiContent: ''},
  }];
  const run = {
    status: 'completed', durationMs: 7300,
    steps: [
      {kind: 'triage', provider: 'ollama', model: 'qwen3:8b', promptTokens: 1200, tokens: 40, durationMs: 800},
      {kind: 'tool_call', durationMs: 4000, summary: 'running generate_image', tools: [
        {name: 'generate_image', status: 'completed', provider: 'fal', model: 'fal-ai/flux/schnell', mediaKind: 'image', mediaCount: 1, costMicros: 3000, durationMs: 3900},
        {name: 'transcribe_audio', status: 'completed', provider: 'replicate', model: 'openai/whisper', costUnknown: true, path: '/Users/ana/Shared/clip.m4a'},
      ]},
      {kind: 'model_call', provider: 'openrouter', model: 'anthropic/claude', promptTokens: 5000, tokens: 300, costMicros: 15000, durationMs: 2000, firstTokenMs: 500},
    ],
  };
  const turn = (id, role, content, extra = {}) => ({schemaVersion: 1, id, conversationId: 'conv_alpha', createdAt: at(2), kind: 'message', role, content, ...extra});
  const details = {
    conv_alpha: {
      conversation: {schemaVersion: 1, id: 'conv_alpha', kind: 'chat', title: 'Storyboard ideas', createdAt: at(1), updatedAt: at(3), provider: {}, defaults: {}, stats: {}},
      turns: [
        turn('turn_000001', 'user', [{type: 'text', text: 'Make a poster from @img_01234567'}]),
        turn('turn_000002', 'assistant', [
          {type: 'text', text: 'Here is the **poster**.'},
          {type: 'image', text: '/atelier-artifact/conv_alpha/img_0123456789abcdef.png'},
        ], {provider: 'openrouter', providerResponse: {harnessRun: run}}),
        turn('turn_000003', 'user', [{type: 'text', text: 'Transcribe the clip'}]),
        turn('turn_000004', 'assistant', [
          {type: 'text', text: 'Done — the transcript is attached.'},
          {type: 'transcript', text: '/atelier-artifact/conv_alpha/trc_0a1b2c3d.vtt'},
          {type: 'markdown', text: '/atelier-artifact/conv_alpha/md_0a1b2c3d.md'},
        ], {provider: 'ollama'}),
      ],
    },
    conv_beta: {
      conversation: {schemaVersion: 1, id: 'conv_beta', kind: 'chat', title: 'Poster draft', projectId: 'proj_1', createdAt: at(1), updatedAt: at(2), provider: {}, defaults: {}, stats: {}},
      turns: [],
    },
  };
  // The composer's seeded draft: two measured clips, so the session can
  // render, remove one, and see the preview go stale. Submitted renders are
  // recorded (lastRender) so the runner can replay their completion events.
  const clipRef = (id, seconds) => ({artifactId: id, conversationId: 'conv_alpha', path: `/Users/ana/.atelier/history/conv_alpha/${id}.mp4`, mimeType: 'video/mp4', kind: 'video', durationSeconds: seconds, width: 1280, height: 720, fps: 30, hasAudio: true});
  const clip = (id, ref) => ({id, ref, inSeconds: 0, outSeconds: ref.durationSeconds, audio: {gainDb: 0, muted: false, detached: false}});
  const compositionDraft = {
    schemaVersion: 1, name: 'Untitled composition', output: {width: 0, height: 0, fps: 0, fit: 'pad'}, audioLanes: [],
    video: [clip('clp_0000000000000000000000a1', clipRef('vid_0a1b2c3d4e5f', 6)), clip('clp_0000000000000000000000a2', clipRef('vid_1a2b3c4d5e6f', 4))],
  };
  // The ＋ Audio door's draft: one music segment on a lane and no video, so
  // the session can export an audio-only mix and download the M4A it lands
  // as. A seed answers with whichever draft the runner last selected (seed);
  // submitted saves of the export's revision land as that cmp_ artifact.
  const audioRef = (id, seconds) => ({artifactId: id, conversationId: 'conv_alpha', path: `/Users/ana/.atelier/history/conv_alpha/${id}.m4a`, mimeType: 'audio/mp4', kind: 'audio', durationSeconds: seconds});
  const seeds = {
    video: compositionDraft,
    audio: {
      schemaVersion: 1, name: 'Swim - BGM', output: {width: 0, height: 0, fps: 0, fit: 'pad'}, video: [],
      audioLanes: [{id: 'lane_1', name: 'Audio 1', gainDb: 0, muted: false, segments: [{id: 'seg_1', ref: audioRef('aud_5e6f7a8b', 8.5), inSeconds: 0, outSeconds: 8.5, startSeconds: 0, gainDb: 0, fadeInSeconds: 0, fadeOutSeconds: 0, ducks: []}]}],
    },
  };
  let renderCount = 0;
  const listeners = {};
  const calls = [];
  const saves = [];
  window.__atelier = {
    calls, listeners, saves, renames: [], lastStream: null, lastRender: null, lastRenderId: null, lastComicSave: null, lastComicExport: null, seed: 'video',
    emit(name, payload) {
      const cbs = listeners[name] || [];
      cbs.forEach((cb) => cb(payload));
      return cbs.length;
    },
    // A tool-driven creation lands the way Go's would: the record on disk
    // (here, the listing the next ListLibraries answers) and then the
    // atelier:libraries-changed event. The session calls both in one step.
    addLibrary(library) {
      libraries.push(library);
    },
  };
  // cancelledSave answers a save-dialog binding as cancelled — the empty
  // path trackSave keeps silent — recording the request so a step can read
  // which door a click reached.
  function cancelledSave(binding) {
    return (req) => {
      saves.push({binding, path: req.path, suggestedName: req.suggestedName});
      return '';
    };
  }
  const answers = {
    GetConfig: () => ({}),
    LoadUIState: () => ({sidebar: {chatsCollapsed: false, librariesCollapsed: false, expandedLibraries: ['lib_1'], expandedProjects: ['proj_1']}, settings: {lastTab: 'providers'}}),
    DefaultDocumentPaperSize: () => 'a4',
    ListConversations: () => conversations,
    // The library tree's read is counted on the side: the runner empties the
    // call log after every step, so a later step proves a re-read happened
    // after some event against this counter, not against the log.
    ListLibraries: () => {
      window.__atelier.libraryReads = (window.__atelier.libraryReads || 0) + 1;
      return libraries;
    },
    ListProjectConversations: (id) => conversations.filter((c) => c.projectId === id),
    // A rename writes the record the way Go does — the title cleaned (inner
    // whitespace collapsed) and the record marked updated — and answers with
    // the summary. renames records what was asked; a title beginning with FAIL
    // is refused, as Go refuses a rename while an edit is still running.
    UpdateConversationTitle: (id, title) => {
      window.__atelier.renames.push({id, title});
      if (title.startsWith('FAIL')) {
        return Promise.reject(new Error('an edit is still running in this conversation; finish or cancel it before renaming'));
      }
      const conversation = conversations.find((item) => item.id === id);
      conversation.title = title.trim().split(/\s+/).join(' ');
      conversation.updatedAt = at(5);
      return conversation;
    },
    GetConversation: (id) => details[id] || {conversation: {schemaVersion: 1, id, kind: 'chat', title: 'New chat', createdAt: at(4), updatedAt: at(4), provider: {}, defaults: {}, stats: {}}, turns: []},
    ListConversationAssets: (id) => assets.filter((a) => a.conversationId === id),
    ListLibraryAssets: () => libraryAssets,
    CheckOllama: (url) => ({online: true, baseURL: url || 'http://localhost:11434', version: '0.6.0'}),
    ListModels: () => [{name: 'qwen3:8b', size: 5000000000, family: 'qwen3', parameter: '8B', capabilities: ['completion', 'tools']}],
    DetectLocalTools: () => ({binaries: [], transcriptionProvider: 'fal'}),
    ListToolPacks: () => toolPacks,
    StreamChat: (req) => {
      window.__atelier.lastStream = req;
      return {requestID: req.requestID, conversationId: req.conversationId || 'conv_new'};
    },
    SetConversationModelOverrides: (id) => ({...conversations[0], id, modelOverrides: {primaryProvider: 'ollama'}}),
    GetConversationUsageReport: (id) => ({
      scope: 'conversation', conversationId: id, title: 'Storyboard ideas',
      conversations: 1, turns: 4, costMicros: 18000, costUnknown: true,
      modelCalls: 2, toolCalls: 3, failedToolCalls: 1, mediaImages: 1, mediaVideos: 0, mediaAudios: 0,
      models: [{provider: 'ollama', model: 'qwen3:8b', calls: 1, promptTokens: 3600, completionTokens: 160, costMicros: 0, costUnknown: false, durationMs: 2300}],
      tools: [{name: 'generate_image', calls: 1, failures: 0, costMicros: 3000, costUnknown: false}],
    }),
    ResolveMarkdownEditSource: () => ({conversationId: 'conv_alpha', conversationTitle: 'Storyboard ideas', artifactId: 'md_0a1b2c3d', url: '/atelier-artifact/conv_alpha/md_0a1b2c3d.md', mimeType: 'text/markdown', format: 'markdown', text: '# Shot list\n\n- Opening wide on the city\n- Close-up on the poster\n', wordCount: 11}),
    ResolveVideoEditSource: (conversationId, artifactId) => ({conversationId: conversationId || '', conversationTitle: conversationId ? 'Poster draft' : 'clip.mp4', artifactId, url: `/atelier-artifact/lib_1/assets/${artifactId}.mp4`, mimeType: 'video/mp4', width: 1280, height: 720, mediaKind: 'video', durationSeconds: 6, sourceDigest: 'smoke-digest', thumbnails: []}),
    // The video editor's render answers a COMPLETED operation, so the editor
    // leaves its busy state at once; the request is kept for the step that
    // asserts on what the Speed tab sent.
    SubmitVideoEdit: (req) => {
      window.__atelier.lastVideoEdit = req;
      return {sessionConversationId: 'conv_edit', createdSession: false, parentConversationId: req.parentConversationId, operation: {
        id: 'editop_smoke1', kind: req.speed ? 'video-speed' : req.trim ? 'video-trim' : 'video-reframe', status: 'completed',
        createdAt: at(4), completedAt: at(4), inputArtifactId: req.inputArtifactId || req.sourceArtifactId, backend: 'ffmpeg', progress: 1,
        resultArtifactId: 'vid_smoke1', resultPath: 'artifacts/vid_smoke1.mp4', resultMimeType: 'video/mp4',
        resultUrl: '/atelier-artifact/conv_edit/artifacts/vid_smoke1.mp4', resultDurationSeconds: 3, notices: [],
        speed: req.speed, trim: req.trim, reframe: req.reframe,
      }};
    },
    SearchConversations: () => ({results: [{conversation: conversations[1], titleMatched: true, matches: []}], truncated: false}),
    SeedComposition: (req) => ({conversationId: req.conversationId, conversationTitle: 'Storyboard ideas', doc: seeds[window.__atelier.seed], missingRefs: [], warnings: []}),
    SaveCompositionEdit: (req) => ({conversationId: req.conversationId, artifactId: 'cmp_6f708192a3b4', url: '/atelier-artifact/conv_alpha/cmp_6f708192a3b4.json', doc: req.doc, summary: 'Swim - BGM · audio-only mix'}),
    // The comic editor's bindings. A saved revision is echoed back as Go
    // echoes it (the server's normalization wins), and kept whole for the step
    // that asserts on what the editor sent. Each save is its own revision —
    // the first keeps the id the session has always seen — kept by id for the
    // Use as source step that puts an earlier revision back on the stage.
    SeedComic: (req) => ({conversationId: req.conversationId, conversationTitle: 'Storyboard ideas', doc: comicSeedDoc, missingRefs: [], warnings: []}),
    ResolveComicMedia: (_conversationID, artifactID) => comicImage(artifactID),
    SaveComicEdit: (req) => {
      window.__atelier.lastComicSave = req;
      const count = (window.__atelier.comicSaves = (window.__atelier.comicSaves || 0) + 1);
      const artifactId = count === 1 ? 'cbc_0123456789abcdef01234567' : `cbc_${String(count).padStart(32, '0')}`;
      (window.__atelier.comicRevisions = window.__atelier.comicRevisions || {})[artifactId] = req.doc;
      return {conversationId: req.conversationId, artifactId, url: `/atelier-artifact/conv_alpha/${artifactId}.json`, doc: req.doc};
    },
    ResolveComicEditSource: (conversationId, artifactId) => ({conversationId, conversationTitle: 'Storyboard ideas', artifactId, url: `/atelier-artifact/conv_alpha/${artifactId}.json`, mimeType: 'application/json', doc: (window.__atelier.comicRevisions || {})[artifactId], missingRefs: [], warnings: []}),
    ListComicProfiles: () => comicProfiles,
    // As Go's normalizeComicProfile does, a profile saved without an id gets one.
    SaveComicProfile: (profile) => {
      const saved = profile.id ? profile : {...profile, id: 'cpr_0123456789abcdef01234568'};
      const index = comicProfiles.findIndex((candidate) => candidate.id === saved.id);
      if (index === -1) comicProfiles.push(saved);
      else comicProfiles[index] = saved;
      return saved;
    },
    DeleteComicProfile: (id) => {
      const index = comicProfiles.findIndex((candidate) => candidate.id === id);
      if (index !== -1) comicProfiles.splice(index, 1);
      return null;
    },
    // The publishing export's job, run the way Go runs it. Submit answers
    // awaiting-pages with one render per page of the saved revision, at the
    // default 2560px long edge; each SubmitComicExportPage takes the PNG the
    // editor rasterized on the stage, and the last one moves the job to
    // packaging — where it waits for the runner to replay the completion
    // (completeComicExport), as Go reports it by event.
    PlanComicPrint: (doc, settings) => {
      (window.__atelier.planPrintCalls = window.__atelier.planPrintCalls || []).push(settings);
      return {sheets: ['Sheet 1 front: [4 | 1]', 'Sheet 1 back: [2 | 3]'], files: ['starlight-runner-print.pdf'], warnings: [], blanks: 0};
    },
    ChooseComicExportFolder: () => '/Users/ana/Desktop/starlight-runner',
    SubmitComicExport: (req) => {
      const pages = (window.__atelier.lastComicSave && window.__atelier.lastComicSave.doc.pages) || [];
      const op = {
        id: 'cexp_smoke', conversationId: req.conversationId, artifactId: req.artifactId,
        status: 'awaiting-pages', stage: 'pages', done: 0, total: pages.length, expected: pages.length, received: 0,
        renders: pages.map((page, index) => ({id: `crend_smoke_${index + 1}`, pageId: page.id, label: `Page ${index + 1}`, width: 1655, height: 2560})),
        warnings: [], validation: [], files: [], outputDir: req.outputDir, startedAt: at(4), updatedAt: at(4),
      };
      window.__atelier.lastComicExport = {request: req, op, pages: []};
      return op;
    },
    SubmitComicExportPage: (opID, renderID, width, height, pngBase64) => {
      const job = window.__atelier.lastComicExport;
      if (!job || job.op.id !== opID) return null;
      job.pages.push({renderID, width, height, bytes: pngBase64.length});
      const received = job.pages.length;
      const packaging = received === job.op.total;
      job.op = {...job.op, received, done: received, status: packaging ? 'packaging' : 'awaiting-pages', stage: packaging ? 'epub' : 'pages', updatedAt: at(4)};
      return job.op;
    },
    SaveAudio: cancelledSave('SaveAudio'),
    SaveVideo: cancelledSave('SaveVideo'),
    // A large dropped clip stages through the real route: Begin mints the id,
    // the slices POST to the upload middleware run-smoke.mjs installs (each
    // answers after a quarter second, so a send pressed during the upload is
    // really waiting on it), and Complete reports the upload at the dropped
    // file's size.
    BeginMediaUpload: () => 'up_smoke',
    CompleteMediaUpload: () => ({
      path: '/Users/ana/.atelier/history/uploads/up_smoke.mp4',
      url: '/atelier-artifact/Users/ana/.atelier/history/uploads/up_smoke.mp4',
      size: 25 * 1024 * 1024, mediaType: 'video/mp4',
    }),
    SubmitCompositionRender: (req) => {
      renderCount += 1;
      window.__atelier.lastRender = req;
      window.__atelier.lastRenderId = `crend_${renderCount}`;
      return {id: `crend_${renderCount}`, mode: req.mode || 'preview', conversationId: req.conversationId, status: 'queued', progress: 0, notices: [], outputSeconds: 0, audioOnly: false, includeAudio: true, previewKey: req.previewKey, auto: !!req.auto, startedAt: at(4), updatedAt: at(4)};
    },
  };
  const call = (name) => (...args) => {
    calls.push(name);
    if (answers[name]) {
      const answer = answers[name](...args);
      // A refused binding hands back its own rejected promise — the way a Go
      // method's error reaches the app — instead of a cloned answer.
      return answer instanceof Promise ? answer : Promise.resolve(JSON.parse(JSON.stringify(answer ?? null)));
    }
    if (/^(List)/.test(name)) return Promise.resolve([]);
    if (/^Has/.test(name)) return Promise.resolve(false);
    return Promise.resolve(null);
  };
  window.go = {main: {App: new Proxy({}, {get: (_, name) => call(String(name))})}};
  window.runtime = new Proxy({}, {get: (_, name) => {
    if (name === 'EventsOnMultiple') {
      return (event, cb) => {
        (listeners[event] = listeners[event] || []).push(cb);
        return () => { listeners[event] = (listeners[event] || []).filter((x) => x !== cb); };
      };
    }
    if (name === 'EventsOff') return (event) => { delete listeners[event]; };
    if (name === 'Environment') return () => Promise.resolve({platform: 'darwin', arch: 'arm64', buildType: 'dev'});
    return () => undefined;
  }});
})();

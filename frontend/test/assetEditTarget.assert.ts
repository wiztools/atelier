import {resolveAssetEditTarget} from '../src/assets/assetEditTarget';

function assert(condition: boolean, message: string): void {
  if (!condition) throw new Error(message);
}

// Uploads follow Model A: target activeConversationID (ignoring upload provenance)
// scoped by composerLibraryID.
const uploadedVideo = {
  id: 'ast_11223344',
  kind: 'video',
  url: '/atelier-artifact/lib_1/assets/ast_11223344.mp4',
  conversationId: 'conv_old_provenance',
  role: 'upload',
};

const activeTarget = resolveAssetEditTarget(uploadedVideo, 'conv_active', 'lib_1');
assert(activeTarget !== null, 'uploaded video is editable in an active library chat');
assert(activeTarget!.kind === 'video', 'preserves kind');
assert(activeTarget!.conversationID === 'conv_active', 'targets active chat, not historical provenance');
assert(activeTarget!.artifactID === 'ast_11223344', 'preserves ast_ artifact id');
assert(activeTarget!.libraryID === 'lib_1', 'carries library scope');

// On a brand-new chat (activeConversationID === ''), uploads open detached.
const detachedTarget = resolveAssetEditTarget(uploadedVideo, '', 'lib_1');
assert(detachedTarget !== null, 'uploaded video is editable from a brand-new chat');
assert(detachedTarget!.conversationID === '', 'detached target carries empty conversationID');
assert(detachedTarget!.libraryID === 'lib_1', 'detached target carries library scope');

// Without composerLibraryID, an upload cannot open.
assert(resolveAssetEditTarget(uploadedVideo, 'conv_active', '') === null, 'upload requires library scope');

// Thumbnail-only video containers (AVI/FLV) stay uneditable for both uploads and conversation clips.
const uploadedAvi = {...uploadedVideo, url: '/atelier-artifact/lib_1/assets/ast_11223344.avi'};
assert(resolveAssetEditTarget(uploadedAvi, 'conv_active', 'lib_1') === null, 'thumbnail-only uploaded AVI has no Edit door');

// All 5 uploadable kinds are editable; comic/composition uploads are not.
for (const kind of ['image', 'video', 'audio', 'transcript', 'markdown']) {
  const row = {id: 'ast_a', kind, url: '/atelier-artifact/lib_1/assets/ast_a.mp4', conversationId: '', role: 'upload'};
  assert(resolveAssetEditTarget(row, '', 'lib_1') !== null, `uploaded ${kind} is editable`);
}
assert(
  resolveAssetEditTarget({id: 'ast_c', kind: 'comic', url: '/atelier-artifact/lib_1/assets/ast_c.json', conversationId: '', role: 'upload'}, 'conv_active', 'lib_1') === null,
  'comic is not an upload-editable kind',
);

// Missing file on disk (empty url) is never editable.
assert(resolveAssetEditTarget({...uploadedVideo, url: ''}, 'conv_active', 'lib_1') === null, 'missing upload url is not editable');

// Derived conversation assets keep their owning asset.conversationId (unchanged).
const derivedImage = {
  id: 'img_aabbccdd',
  kind: 'image',
  url: '/atelier-artifact/conv_sibling/img_aabbccdd.png',
  conversationId: 'conv_sibling',
  role: 'assistant',
};
const derivedTarget = resolveAssetEditTarget(derivedImage, 'conv_active', 'lib_1');
assert(derivedTarget !== null, 'derived image is editable');
assert(derivedTarget!.conversationID === 'conv_sibling', 'derived asset targets its own conversation');
assert(derivedTarget!.libraryID === '', 'derived asset needs no library override');

const derivedNoConv = {...derivedImage, conversationId: ''};
assert(resolveAssetEditTarget(derivedNoConv, 'conv_active', 'lib_1') === null, 'derived asset without conversationId is not editable');

console.log('asset edit target tests passed');

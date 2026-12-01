import {videoThumbnailOnlySrc} from '../mediaIntake';

// Pure host-targeting rule for the Assets panel's Edit affordance (and the
// image preview lightbox). Kept free of React and wailsjs bindings so it runs
// under a standalone .cjs unit-test runner (see assetSearch.ts).

export type EditableAssetKind =
  | 'image'
  | 'video'
  | 'audio'
  | 'transcript'
  | 'markdown'
  | 'comic'
  | 'composition';

export type AssetEditTarget = {
  kind: EditableAssetKind;
  // Empty when editing an uploaded library asset from a brand-new chat —
  // the editor opens detached and births its host chat on first edit/save.
  conversationID: string;
  artifactID: string;
  // Non-empty when opening an uploaded library asset (ast_*); scopes library
  // resolution on the Go side. Empty for conversation-owned artifacts.
  libraryID: string;
};

type AssetEditRow = {
  id: string;
  kind: string;
  url?: string;
  conversationId: string;
  role: string;
};

const uploadEditableKinds = new Set<EditableAssetKind>([
  'image',
  'video',
  'audio',
  'transcript',
  'markdown',
]);

const conversationEditableKinds = new Set<EditableAssetKind>([
  'image',
  'video',
  'audio',
  'transcript',
  'markdown',
  'comic',
  'composition',
]);

// resolveAssetEditTarget determines whether an Assets-panel card can open an
// editor and which host conversation + library scope it targets:
// - Uploaded library assets (role "upload") follow Model A: they target the
//   currently active chat (or "" on a brand-new chat for detached birth) under
//   composerLibraryID, ignoring any historical upload provenance conversationId.
// - Derived conversation assets keep their owning asset.conversationId.
export function resolveAssetEditTarget(
  asset: AssetEditRow,
  activeConversationID: string,
  composerLibraryID: string,
): AssetEditTarget | null {
  if (!asset.url) {
    return null;
  }
  if (asset.kind === 'video' && videoThumbnailOnlySrc(asset.url)) {
    return null;
  }
  if (asset.role === 'upload') {
    const libraryID = composerLibraryID.trim();
    if (!libraryID || !uploadEditableKinds.has(asset.kind as EditableAssetKind)) {
      return null;
    }
    return {
      kind: asset.kind as EditableAssetKind,
      conversationID: activeConversationID.trim(),
      artifactID: asset.id,
      libraryID,
    };
  }
  const conversationID = asset.conversationId.trim();
  if (!conversationID || !conversationEditableKinds.has(asset.kind as EditableAssetKind)) {
    return null;
  }
  return {
    kind: asset.kind as EditableAssetKind,
    conversationID,
    artifactID: asset.id,
    libraryID: '',
  };
}

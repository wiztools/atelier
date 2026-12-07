import {useEffect, useLayoutEffect, useMemo, useRef, useState} from 'react';
import * as AppBindings from '../../wailsjs/go/main/App';
import {
  AdoptComicPagePNG,
  ExportComicPDF,
  ImportComicImages,
  ListComicExports,
  ListComicProfiles,
  SaveComic,
  SaveComicEdit,
  SaveComicPDF,
  SaveImage,
  SubmitComicExport,
  SubmitComicExportPage,
} from '../../wailsjs/go/main/App';
import {main} from '../../wailsjs/go/models';
import {EventsOn} from '../../wailsjs/runtime/runtime';
import comicFontURL from '../assets/fonts/ComicNeue-Bold.ttf?url';
import {notifyError, notifySuccess, trackSave} from '../notifications';
import {ComicDetailsDialog} from './ComicDetailsDialog';
import {ComicExportDialog, ComicPublishOptions} from './ComicExportDialog';
import {ComicInsertPageDialog} from './ComicInsertPageDialog';
import {ComicProfilesDialog} from './ComicProfilesDialog';
import {EditsPanel} from './EditsPanel';
import {EditorHeader} from './EditorHeader';
import {MediaPicker} from './MediaPicker';
import {
  ComicDoc,
  ComicMediaRef,
  ComicPageRole,
  ComicPageType,
  ComicPoint,
  ComicPublication,
  ComicText,
  ComicTextKind,
  addImagePages,
  addPage,
  addText,
  addPanel,
  addUnplacedImage,
  comicAspectPresets,
  comicBorderMax,
  comicDefaultAspect,
  comicDocSummary,
  comicGridPanels,
  comicGutterMax,
  comicImagePlacement,
  comicMaxPages,
  comicMaxPanelVertices,
  comicPageAspect,
  comicPageSection,
  comicPageSize,
  comicPageTypeInfo,
  comicPageTypeKnown,
  comicPageTypes,
  comicPlainOutlineEm,
  comicPointInPolygon,
  comicPolygonPointsString,
  comicBalloonTailBase,
  comicProblems,
  comicRectPoints,
  comicRoleBackCover,
  comicRoleFrontCover,
  comicSFXPoints,
  comicTextDefaults,
  comicTextKinds,
  comicWrapText,
  duplicatePage,
  movePanel,
  normalizeComicDoc,
  removePage,
  removePanel,
  removeText,
  removeUnplacedImage,
  renameComic,
  reorderPage,
  sameComicDoc,
  setAllPagesAspect,
  setPageAlt,
  setPageAspect,
  setPageRole,
  setPageType,
  setPanelFit,
  setPanelFocus,
  setPanelImage,
  setPanelPoints,
  setPanelZoom,
  setTextContent,
  setTextKind,
  setTextRect,
  setTextSize,
  setTextTail,
  setComicStyle,
  toWireDoc,
  updatePublication,
  validPanelGeometry,
} from './comicModel';
import {ComicPublishingProfile, addComicCoverText} from './comicPublishing';
import {artifactImageURL, formatEditorError, profileFromBook} from './comicWire';
import './comicEditor.css';
import {DetachedDraft, detachedDraftLifecycle} from './detachedDraft';

export type ComicEditorHandle = {
  source: main.ComicSourceInfo;
  // The comic conversation's library scope for the media picker, resolved
  // from its own record when the editor opens — the openSubtitleEditor rule:
  // a project conversation outside the sidebar's recency window keeps its
  // library scope, an independent conversation passes none.
  libraryID: string;
  // Set only on a DETACHED draft — opened with no conversation from the ＋
  // actions on a brand-new chat. Its first save materializes the host
  // conversation from this captured context.
  draft?: DetachedDraft;
};

type EditorLogEntry = {
  name: string;
  pages: number;
  at: string;
  artifactId: string;
  url: string;
};

// One export row in the Edits panel — a PDF the user filed (Download
// re-files it without re-rendering), or a page PNG adopted into the
// conversation (Download reads the artifact back out).
type EditorExportEntry = {
  label: string;
  at: string;
  detail: string;
  url?: string;
  path?: string;
  fileName?: string;
};

type Selection =
  | {kind: 'doc'}
  | {kind: 'panel'; panelID: string}
  | {kind: 'text'; textID: string};

type Tool = 'select' | 'rect' | 'polygon';

type TextCorner = 'nw' | 'ne' | 'sw' | 'se';

type Drag =
  | {kind: 'panel-move'; panelID: string; startPage: ComicPoint; original: ComicPoint[]}
  | {kind: 'vertex'; panelID: string; index: number}
  | {kind: 'rect'; start: ComicPoint}
  | {kind: 'pan-focus'; panelID: string; startClient: {x: number; y: number}; startFocusX: number; startFocusY: number}
  | {kind: 'text-move'; textID: string; startPage: ComicPoint; origX: number; origY: number}
  | {kind: 'text-resize'; textID: string; corner: TextCorner; startPage: ComicPoint; origX: number; origY: number; origW: number; origH: number}
  | {kind: 'tail'; textID: string};

// The Edits panel's height clamp needs this editor's content floor: header +
// toolbar + the stage's minimum + paddings.
const editsPanelBodyReservePx = 700;
const undoLimit = 100;
// The canvas viewBox width; the height follows the page's aspect ratio.
const pageViewWidth = 1000;

function asArray<T>(value: T[] | null | undefined): T[] {
  return Array.isArray(value) ? value : [];
}

// firstAddedPageID finds the page an edit added. It has to be read against
// the doc the edit REPLACED: commit moves docRef.current on before a handler
// looks, and against the new doc every page is an old one, so the lookup
// never matched (＋ then fell through to the last page — the back cover,
// whenever one is pinned — and ⧉ and the import never left the source).
function firstAddedPageID(previous: ComicDoc, next: ComicDoc): string | undefined {
  return next.pages.find((candidate) => !previous.pages.some((old) => old.id === candidate.id))?.id;
}

// The lettering kinds as the toolbar and the inspector name them: the hover
// title carries what the button adds, the label the kind's name.
const textKindTitles: Record<ComicTextKind, string> = {
  balloon: 'Add a speech balloon (drag its tail at a speaker)',
  caption: "Add a caption box (the narrator's voice)",
  sfx: 'Add a sound-effect burst',
  plain: 'Add plain text — a title, a credit line, a copyright notice: letters with a white outline and no box',
};
const textKindLabels: Record<ComicTextKind, string> = {
  balloon: 'Speech balloon',
  caption: 'Caption box',
  sfx: 'Sound burst',
  plain: 'Plain text',
};
// The empty-element hover text names the kind until something is typed.
const textKindEmptyTitles: Record<ComicTextKind, string> = {
  balloon: 'Speech balloon — select to edit',
  caption: 'Caption — select to edit',
  sfx: 'Sound effect — select to edit',
  plain: 'Plain text — select to edit',
};

// BalloonIcon/CaptionIcon/SFXIcon/PlainIcon — the app's 24-viewBox stroke
// glyphs; the hover title carries the verb, the aria-label the name.
function BalloonIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <ellipse cx="12" cy="9.5" rx="8.5" ry="6" />
      <path d="M9.5 15.2 7 20l6-4.4" />
    </svg>
  );
}

function CaptionIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <rect x="3" y="6" width="18" height="12" rx="1.5" />
      <path d="M6.5 10.5h11M6.5 13.5h7" />
    </svg>
  );
}

function SFXIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinejoin="round" aria-hidden="true">
      <polygon points="12,2 14.37,6.27 19.07,4.93 17.73,9.63 22,12 17.73,14.37 19.07,19.07 14.37,17.73 12,22 9.63,17.73 4.93,19.07 6.27,14.37 2,12 6.27,9.63 4.93,4.93 9.63,6.27" />
    </svg>
  );
}

// PlainIcon is a capital T over a baseline — letters with nothing around them.
function PlainIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M5 6V4h14v2M12 4v16M9 20h6" />
    </svg>
  );
}

const textKindIcons: Record<ComicTextKind, () => React.JSX.Element> = {
  balloon: BalloonIcon,
  caption: CaptionIcon,
  sfx: SFXIcon,
  plain: PlainIcon,
};

// pageTabTitle is a page tab's hover text: what pins a cover, what a typed
// page is, or the reorder hint.
function pageTabTitle(page: {role?: string; type?: string}): string {
  if (page.role) return `Pinned ${page.role.replace('-', ' ')}`;
  if (comicPageTypeKnown(page.type ?? '')) {
    return `${comicPageTypeInfo(page.type ?? '').label} — takes no page number and is named by its type in the EPUB’s table of contents. Click to view, or drag to reorder (shortcut: [ and ])`;
  }
  return 'Click to view, or drag to reorder (shortcut: [ and ])';
}

// ChevronIcon points a page-strip scroll arrow: back flips it left.
function ChevronIcon({back}: {back?: boolean}) {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d={back ? 'M15 5l-7 7 7 7' : 'M9 5l7 7-7 7'} />
    </svg>
  );
}

// ApplyToAllIcon is a stack of pages — one shape for the whole book.
function ApplyToAllIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <rect x="10" y="10" width="11" height="11" rx="2" />
      <path d="M6 17V8.5A2.5 2.5 0 0 1 8.5 6H17" />
      <path d="M2 13V4.5A2.5 2.5 0 0 1 4.5 2H13" />
    </svg>
  );
}

// clampRing bounds a polygon into the page — the live form of
// validPanelGeometry's clamp, applied before the gate so a drag at the page
// edge sticks to it instead of vibrating.
function clampRing(points: ComicPoint[]): ComicPoint[] {
  return points.map((point) => ({
    x: Math.min(1, Math.max(0, point.x)),
    y: Math.min(1, Math.max(0, point.y)),
  }));
}

export function ComicEditor(props: {
  handle: ComicEditorHandle;
  libraryID?: string;
  // True while hidden beneath another screen (Settings): shortcuts detach,
  // all edit state stays.
  suspended?: boolean;
  onClose: () => void;
  onOpenParent: (conversationID: string) => void;
  onDirtyChange?: (dirty: boolean) => void;
  // Fired after a save lands a new artifact on the conversation so the parent
  // can refresh the sidebar and the assets panel.
  onSavedToConversation?: (conversationID: string) => void;
  // Fired instead when a DETACHED draft's first save gave birth to its host
  // conversation: the parent adopts it (reveals the row, moves the new chat's
  // unsent text into it, makes it the active conversation).
  onConversationCreated?: (conversationID: string) => void;
  // The media picker's per-row Preview: routes the asset into the app-level
  // preview dialog (EditorSlot wires the kind split) without leaving the picker.
  onPreview?: (asset: main.ConversationAsset) => void;
}) {
  const {source} = props.handle;
  // The host conversation. A detached draft starts with none and adopts the
  // one its first save creates — state plus ref, like the composer's, so the
  // picker, saves, exports, and the parent link follow the materialization
  // without remounting the editor.
  const [conversationID, setConversationID] = useState(source.conversationId);
  const conversationIDRef = useRef(source.conversationId);

  const [doc, setDoc] = useState<ComicDoc>(() => normalizeComicDoc(source.doc));
  const [baseline, setBaseline] = useState<ComicDoc>(() => normalizeComicDoc(source.doc));
  const [undoStack, setUndoStack] = useState<ComicDoc[]>([]);
  const [redoStack, setRedoStack] = useState<ComicDoc[]>([]);
  const [selection, setSelection] = useState<Selection>({kind: 'doc'});
  const [nameDraft, setNameDraft] = useState(() => normalizeComicDoc(source.doc).name);

  const [activeArtifactID, setActiveArtifactID] = useState(source.artifactId ?? '');
  const [loadingRevision, setLoadingRevision] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [missingRefs, setMissingRefs] = useState<Set<string>>(() => new Set(asArray(source.missingRefs)));

  const [mediaAssets, setMediaAssets] = useState<main.ConversationAsset[]>([]);
  const [pickerOpen, setPickerOpen] = useState(false);
  const [pickerError, setPickerError] = useState('');
  const [addingIDs, setAddingIDs] = useState<string[]>([]);

  const [log, setLog] = useState<EditorLogEntry[]>([]);
  const [exportsLog, setExportsLog] = useState<EditorExportEntry[]>([]);
  const [saving, setSaving] = useState(false);
  const [exporting, setExporting] = useState(false);

  const [tool, setTool] = useState<Tool>('select');
  const [activePageID, setActivePageID] = useState(() => normalizeComicDoc(source.doc).pages[0]?.id ?? '');
  // The polygon pen's placed points, in page coordinates.
  const [draftPoints, setDraftPoints] = useState<ComicPoint[]>([]);
  const [cursorPage, setCursorPage] = useState<ComicPoint | null>(null);
  const [drag, setDrag] = useState<Drag | null>(null);
  // The tray item a pointer-drag carries: artifact id plus its display URL.
  const [trayDrag, setTrayDrag] = useState<{ref: ComicMediaRef; client: {x: number; y: number}} | null>(null);

  // A ref mirror of the doc so async picker adds always commit against the
  // newest state (the video editor's stale-resolve discipline).
  const docRef = useRef(doc);
  useEffect(() => {
    docRef.current = doc;
  }, [doc]);

  const dirty = !sameComicDoc(doc, baseline);
  const problems = useMemo(() => comicProblems(doc), [doc]);
  const page = doc.pages.find((candidate) => candidate.id === activePageID) ?? doc.pages[0];
  const pageAspect = useMemo(() => (page ? comicPageAspect(page) : {ratio: 1, name: comicDefaultAspect}), [page]);
  const pageSize = useMemo(() => comicPageSize(pageAspect.ratio, pageViewWidth), [pageAspect]);
  // Apply-to-all has nothing to do once every page carries this page's shape.
  const aspectIsBookWide = useMemo(() => !page || doc.pages.every((candidate) => candidate.aspect === page.aspect && candidate.customAspect === page.customAspect), [doc, page]);
  const selectedPanel = selection.kind === 'panel' ? doc.pages.flatMap((candidate) => candidate.panels).find((panel) => panel.id === selection.panelID) : undefined;
  const selectedText = selection.kind === 'text' ? doc.pages.flatMap((candidate) => candidate.texts).find((text) => text.id === selection.textID) : undefined;
  const refCounts = useMemo(() => {
    const counts: Record<string, number> = {};
    for (const candidate of doc.pages) {
      for (const panel of candidate.panels) {
        if (panel.image) counts[panel.image.ref.artifactId] = (counts[panel.image.ref.artifactId] ?? 0) + 1;
      }
    }
    return counts;
  }, [doc]);

  // commit folds one edit into the document: the previous doc lands on the
  // undo stack (capped), redo clears.
  const commit = (next: ComicDoc) => {
    setUndoStack((stack) => [...stack, docRef.current].slice(-undoLimit));
    setRedoStack([]);
    setDoc(next);
    docRef.current = next;
  };
  // Drags coalesce to ONE undo entry, taken lazily: a pointerdown that never
  // moves (a plain select click) pushes nothing.
  const pushUndoSnapshot = () => {
    setUndoStack((stack) => [...stack, docRef.current].slice(-undoLimit));
    setRedoStack([]);
  };
  const dragChangedRef = useRef(false);
  const applyLive = (next: ComicDoc) => {
    if (sameComicDoc(next, docRef.current)) {
      return;
    }
    if (!dragChangedRef.current) {
      dragChangedRef.current = true;
      pushUndoSnapshot();
    }
    setDoc(next);
    docRef.current = next;
  };
  const undo = () => {
    setUndoStack((stack) => {
      if (!stack.length) return stack;
      const previous = stack[stack.length - 1];
      setRedoStack((redo) => [...redo, docRef.current].slice(-undoLimit));
      setDoc(previous);
      docRef.current = previous;
      return stack.slice(0, -1);
    });
  };
  const redo = () => {
    setRedoStack((stack) => {
      if (!stack.length) return stack;
      const next = stack[stack.length - 1];
      setUndoStack((history) => [...history, docRef.current].slice(-undoLimit));
      setDoc(next);
      docRef.current = next;
      return stack.slice(0, -1);
    });
  };

  useEffect(() => {
    props.onDirtyChange?.(dirty);
  }, [dirty]);

  // The picker's dual-scope candidates: the conversation's assets widened to
  // its library — the same fold the composer performs, images only. A
  // detached draft has no conversation yet, so its scope is the library alone.
  useEffect(() => {
    let cancelled = false;
    const load = async () => {
      try {
        const conversationAssets = conversationID ? asArray(await AppBindings.ListConversationAssets(conversationID)) : [];
        let combined = conversationAssets;
        if (props.libraryID) {
          const libraryAssets = asArray(await AppBindings.ListLibraryAssets(props.libraryID));
          const seen = new Set(combined.map((asset) => asset.id));
          combined = [...combined, ...libraryAssets.filter((asset) => !seen.has(asset.id))];
        }
        if (!cancelled) {
          setMediaAssets(combined.filter((asset) => asset.kind === 'image'));
        }
      } catch (error) {
        if (!cancelled) {
          setLoadError(`Loading the conversation's media failed: ${formatEditorError(error)}`);
        }
      }
    };
    void load();
    return () => {
      cancelled = true;
    };
  }, [conversationID, props.libraryID]);

  const svgRef = useRef<SVGSVGElement | null>(null);
  const clientToPage = (clientX: number, clientY: number): ComicPoint => {
    const rect = svgRef.current?.getBoundingClientRect();
    if (!rect || rect.width <= 0 || rect.height <= 0) {
      return {x: 0, y: 0};
    }
    return {
      x: Math.min(1, Math.max(0, (clientX - rect.left) / rect.width)),
      y: Math.min(1, Math.max(0, (clientY - rect.top) / rect.height)),
    };
  };

  // ——— panel gestures ———

  const beginPanelDrag = (event: React.PointerEvent, panelID: string, alt: boolean) => {
    if (event.button !== 0 || props.suspended) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    setSelection({kind: 'panel', panelID});
    const panel = docRef.current.pages.flatMap((candidate) => candidate.panels).find((candidate) => candidate.id === panelID);
    if (!panel) {
      return;
    }
    dragChangedRef.current = false;
    if (alt && panel.image && panel.image.fit === 'cover') {
      // Alt-drag pans a cover crop; a plain drag moves the frame.
      setDrag({kind: 'pan-focus', panelID, startClient: {x: event.clientX, y: event.clientY}, startFocusX: panel.image.focusX, startFocusY: panel.image.focusY});
      return;
    }
    setDrag({kind: 'panel-move', panelID, startPage: clientToPage(event.clientX, event.clientY), original: panel.points.map((point) => ({...point}))});
  };

  const beginVertexDrag = (event: React.PointerEvent, panelID: string, index: number) => {
    if (event.button !== 0 || props.suspended) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    setSelection({kind: 'panel', panelID});
    dragChangedRef.current = false;
    setDrag({kind: 'vertex', panelID, index});
  };

  const beginTextDrag = (event: React.PointerEvent, text: ComicText) => {
    if (event.button !== 0 || props.suspended) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    setSelection({kind: 'text', textID: text.id});
    dragChangedRef.current = false;
    setDrag({kind: 'text-move', textID: text.id, startPage: clientToPage(event.clientX, event.clientY), origX: text.x, origY: text.y});
  };

  const beginTextResize = (event: React.PointerEvent, text: ComicText, corner: TextCorner) => {
    if (event.button !== 0 || props.suspended) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    setSelection({kind: 'text', textID: text.id});
    dragChangedRef.current = false;
    setDrag({kind: 'text-resize', textID: text.id, corner, startPage: clientToPage(event.clientX, event.clientY), origX: text.x, origY: text.y, origW: text.width, origH: text.height});
  };

  const beginTailDrag = (event: React.PointerEvent, textID: string) => {
    if (event.button !== 0 || props.suspended) {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    setSelection({kind: 'text', textID});
    dragChangedRef.current = false;
    setDrag({kind: 'tail', textID});
  };

  // addLettering stamps a new element centered on the page and selects it —
  // the toolbar buttons' one gesture.
  const addLettering = (kind: ComicTextKind) => {
    if (!page) {
      return;
    }
    const next = addText(docRef.current, page.id, kind);
    const created = next.pages.find((candidate) => candidate.id === page.id)?.texts.find((text) => !docRef.current.pages.flatMap((candidate) => candidate.texts).some((existing) => existing.id === text.id));
    commit(next);
    if (created) {
      setSelection({kind: 'text', textID: created.id});
    }
  };

  // insertVertex splits the edge under the cursor at its midpoint (commit —
  // one undo entry); deleteVertex removes one (⌥-click), refusing when the
  // result would break the geometry gate.
  const insertVertex = (panelID: string, edgeIndex: number) => {
    const panel = docRef.current.pages.flatMap((candidate) => candidate.panels).find((candidate) => candidate.id === panelID);
    if (!panel || panel.points.length >= comicMaxPanelVertices) {
      return;
    }
    const a = panel.points[edgeIndex];
    const b = panel.points[(edgeIndex + 1) % panel.points.length];
    const ring = [...panel.points.map((point) => ({...point}))];
    ring.splice(edgeIndex + 1, 0, {x: (a.x + b.x) / 2, y: (a.y + b.y) / 2});
    commit(setPanelPoints(docRef.current, panelID, ring));
  };

  const deleteVertex = (panelID: string, index: number) => {
    const panel = docRef.current.pages.flatMap((candidate) => candidate.panels).find((candidate) => candidate.id === panelID);
    if (!panel || panel.points.length <= 3) {
      return;
    }
    const ring = panel.points.filter((_, candidateIndex) => candidateIndex !== index);
    if (!validPanelGeometry(ring)) {
      return;
    }
    commit(setPanelPoints(docRef.current, panelID, ring));
  };

  const placePolygonPoint = (event: React.PointerEvent | React.MouseEvent) => {
    if (props.suspended) {
      return;
    }
    const point = clientToPage(event.clientX, event.clientY);
    if (draftPoints.length >= 3) {
      const first = draftPoints[0];
      const dx = (point.x - first.x) * pageSize.width;
      const dy = (point.y - first.y) * pageSize.height;
      if (Math.hypot(dx, dy) <= 14) {
        closePolygonDraft();
        return;
      }
    }
    setDraftPoints((points) => (points.length >= comicMaxPanelVertices ? points : [...points, point]));
    setCursorPage(point);
  };

  const closePolygonDraft = () => {
    if (draftPoints.length < 3 || !page) {
      setDraftPoints([]);
      return;
    }
    const next = addPanel(docRef.current, page.id, draftPoints);
    const created = next.pages.find((candidate) => candidate.id === page.id)?.panels.find((panel) => !docRef.current.pages.flatMap((candidate) => candidate.panels).some((existing) => existing.id === panel.id));
    commit(next);
    if (created) {
      setSelection({kind: 'panel', panelID: created.id});
    }
    setDraftPoints([]);
    setTool('select');
  };

  const cancelDraft = () => {
    setDraftPoints([]);
    setTool('select');
  };

  // ——— global drag / keyboard effects ———

  useEffect(() => {
    if (!drag) {
      return;
    }
    const onMove = (event: PointerEvent) => {
      switch (drag.kind) {
        case 'panel-move': {
          const current = docRef.current;
          const panel = current.pages.flatMap((candidate) => candidate.panels).find((candidate) => candidate.id === drag.panelID);
          if (!panel) {
            return;
          }
          const now = clientToPage(event.clientX, event.clientY);
          const dx = now.x - drag.startPage.x;
          const dy = now.y - drag.startPage.y;
          applyLive(setPanelPoints(current, drag.panelID, clampRing(drag.original.map((point) => ({x: point.x + dx, y: point.y + dy})))));
          return;
        }
        case 'vertex': {
          const current = docRef.current;
          const panel = current.pages.flatMap((candidate) => candidate.panels).find((candidate) => candidate.id === drag.panelID);
          if (!panel) {
            return;
          }
          const now = clientToPage(event.clientX, event.clientY);
          const ring = panel.points.map((point, index) => (index === drag.index ? now : {...point}));
          applyLive(setPanelPoints(current, drag.panelID, clampRing(ring)));
          return;
        }
        case 'rect':
          setCursorPage(clientToPage(event.clientX, event.clientY));
          return;
        case 'pan-focus': {
          const current = docRef.current;
          const panel = current.pages.flatMap((candidate) => candidate.panels).find((candidate) => candidate.id === drag.panelID);
          if (!panel?.image) {
            return;
          }
          const rect = svgRef.current?.getBoundingClientRect();
          if (!rect || rect.width <= 0) {
            return;
          }
          const dx = (event.clientX - drag.startClient.x) / rect.width;
          const dy = (event.clientY - drag.startClient.y) / rect.height;
          applyLive(setPanelFocus(current, drag.panelID, drag.startFocusX - dx, drag.startFocusY - dy));
          return;
        }
        case 'text-move': {
          const current = docRef.current;
          const text = current.pages.flatMap((candidate) => candidate.texts).find((candidate) => candidate.id === drag.textID);
          if (!text) {
            return;
          }
          const now = clientToPage(event.clientX, event.clientY);
          applyLive(setTextRect(current, drag.textID, drag.origX + now.x - drag.startPage.x, drag.origY + now.y - drag.startPage.y, text.width, text.height));
          return;
        }
        case 'text-resize': {
          const current = docRef.current;
          if (!current.pages.flatMap((candidate) => candidate.texts).some((candidate) => candidate.id === drag.textID)) {
            return;
          }
          const now = clientToPage(event.clientX, event.clientY);
          const dx = now.x - drag.startPage.x;
          const dy = now.y - drag.startPage.y;
          let x = drag.origX;
          let y = drag.origY;
          let width = drag.origW;
          let height = drag.origH;
          if (drag.corner === 'nw') {
            x = drag.origX + dx;
            y = drag.origY + dy;
            width = drag.origW - dx;
            height = drag.origH - dy;
          } else if (drag.corner === 'ne') {
            y = drag.origY + dy;
            width = drag.origW + dx;
            height = drag.origH - dy;
          } else if (drag.corner === 'sw') {
            x = drag.origX + dx;
            width = drag.origW - dx;
            height = drag.origH + dy;
          } else {
            width = drag.origW + dx;
            height = drag.origH + dy;
          }
          applyLive(setTextRect(current, drag.textID, x, y, width, height));
          return;
        }
        case 'tail': {
          const now = clientToPage(event.clientX, event.clientY);
          applyLive(setTextTail(docRef.current, drag.textID, now.x, now.y));
          return;
        }
      }
    };
    const onUp = () => {
      if (drag.kind === 'rect' && cursorPage && page) {
        const ring = validPanelGeometry(comicRectPoints(Math.min(drag.start.x, cursorPage.x), Math.min(drag.start.y, cursorPage.y), Math.abs(cursorPage.x - drag.start.x), Math.abs(cursorPage.y - drag.start.y)));
        if (ring) {
          const next = addPanel(docRef.current, page.id, ring);
          const created = next.pages.find((candidate) => candidate.id === page.id)?.panels.find((panel) => !docRef.current.pages.flatMap((candidate) => candidate.panels).some((existing) => existing.id === panel.id));
          commit(next);
          if (created) {
            setSelection({kind: 'panel', panelID: created.id});
          }
        }
      }
      dragChangedRef.current = false;
      setDrag(null);
      setCursorPage(null);
    };
    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onUp);
    return () => {
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onUp);
    };
  }, [drag, cursorPage, page]);

  // The tray item a pointer carries: a floating ghost follows the cursor and
  // the drop lands by hit test — over a panel assigns, over empty canvas
  // stamps a default rect panel with the image in it. A press that never
  // moves (≤6px) reads as a click: the selected panel takes the image, or a
  // centered default panel is stamped when none is selected.
  useEffect(() => {
    if (!trayDrag) {
      return;
    }
    const start = trayDrag.client;
    const onMove = (event: PointerEvent) => {
      setTrayDrag((current) => (current ? {...current, client: {x: event.clientX, y: event.clientY}} : current));
    };
    const onUp = (event: PointerEvent) => {
      const carried = trayDrag;
      setTrayDrag(null);
      if (!carried || !page) {
        return;
      }
      const clicked = Math.hypot(event.clientX - start.x, event.clientY - start.y) <= 6;
      const svgRect = svgRef.current?.getBoundingClientRect();
      const current = docRef.current;
      const assignOrCreate = (point: ComicPoint) => {
        const target = clicked && selection.kind === 'panel'
          ? current.pages.flatMap((candidate) => candidate.panels).find((panel) => panel.id === selection.panelID)
          : page.panels.find((panel) => comicPointInPolygon(panel.points, point.x, point.y));
        if (target) {
          commit(setPanelImage(current, target.id, carried.ref));
          setSelection({kind: 'panel', panelID: target.id});
          return;
        }
        const halfW = 0.15;
        const halfH = 0.11;
        const ring = comicRectPoints(Math.max(0, point.x - halfW), Math.max(0, point.y - halfH), Math.min(1, point.x + halfW) - Math.max(0, point.x - halfW), Math.min(1, point.y + halfH) - Math.max(0, point.y - halfH));
        const next = addPanel(current, page.id, ring);
        const created = next.pages.find((candidate) => candidate.id === page.id)?.panels.find((panel) => !current.pages.flatMap((candidate) => candidate.panels).some((existing) => existing.id === panel.id));
        if (!created) {
          return;
        }
        commit(setPanelImage(next, created.id, carried.ref));
        setSelection({kind: 'panel', panelID: created.id});
      };
      if (clicked) {
        // A click fills the selected panel, or stamps a centered default.
        const target = selection.kind === 'panel'
          ? current.pages.flatMap((candidate) => candidate.panels).find((panel) => panel.id === selection.panelID)
          : undefined;
        if (target) {
          commit(setPanelImage(current, target.id, carried.ref));
        } else {
          assignOrCreate({x: 0.5, y: 0.5});
        }
        return;
      }
      if (!svgRect) {
        return;
      }
      const within = event.clientX >= svgRect.left && event.clientX <= svgRect.right && event.clientY >= svgRect.top && event.clientY <= svgRect.bottom;
      if (!within) {
        return;
      }
      assignOrCreate(clientToPage(event.clientX, event.clientY));
    };
    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onUp);
    return () => {
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onUp);
    };
  }, [trayDrag, page, selection]);

  // deleteSelectedPanel returns the image to the palette (the tray entry
  // never left), so nothing is ever lost by a delete.
  const deleteSelectedPanel = () => {
    if (selection.kind !== 'panel') {
      return;
    }
    commit(removePanel(docRef.current, selection.panelID));
    setSelection({kind: 'doc'});
  };

  useEffect(() => {
    if (props.suspended) {
      return;
    }
    const onKeyDown = (event: KeyboardEvent) => {
      // The image picker sits above every dialog: Escape closes it alone.
      if (pickerPick) {
        if (event.key === 'Escape') {
          event.preventDefault();
          endPick(null);
        }
        return;
      }
      // A dialog on top owns the keyboard: its fields keep their own undo,
      // and nothing here deletes a page under a modal.
      if (detailsOpen || publishOpen || insertOpen || profileEditor) {
        return;
      }
      const target = event.target as HTMLElement | null;
      const typing = target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.isContentEditable);
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'z') {
        event.preventDefault();
        if (event.shiftKey) {
          redo();
        } else {
          undo();
        }
        return;
      }
      if (typing) {
        return;
      }
      if (event.key === '[' || ((event.metaKey || event.ctrlKey) && event.key === 'ArrowLeft')) {
        const idx = docRef.current.pages.findIndex((p) => p.id === activePageID);
        if (idx > 0) {
          event.preventDefault();
          setActivePageID(docRef.current.pages[idx - 1].id);
          setSelection({kind: 'doc'});
          setDraftPoints([]);
        }
        return;
      }
      if (event.key === ']' || ((event.metaKey || event.ctrlKey) && event.key === 'ArrowRight')) {
        const idx = docRef.current.pages.findIndex((p) => p.id === activePageID);
        if (idx >= 0 && idx < docRef.current.pages.length - 1) {
          event.preventDefault();
          setActivePageID(docRef.current.pages[idx + 1].id);
          setSelection({kind: 'doc'});
          setDraftPoints([]);
        }
        return;
      }
      if (event.key === 'Escape') {
        if (draftPoints.length > 0 || tool !== 'select') {
          cancelDraft();
        } else {
          setSelection({kind: 'doc'});
        }
        return;
      }
      if (event.key === 'Enter' && tool === 'polygon' && draftPoints.length >= 3) {
        event.preventDefault();
        closePolygonDraft();
        return;
      }
      if ((event.key === 'Delete' || event.key === 'Backspace') && selection.kind === 'panel') {
        event.preventDefault();
        deleteSelectedPanel();
      }
      if ((event.key === 'Delete' || event.key === 'Backspace') && selection.kind === 'text') {
        event.preventDefault();
        commit(removeText(docRef.current, selection.textID));
        setSelection({kind: 'doc'});
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  });

  // ——— media intake ———

  // addMedia resolves and measures one picked image, then lands it in the
  // unplaced tray — the seed's landing and the picker's are one shape.
  const addMedia = async (asset: main.ConversationAsset) => {
    setPickerError('');
    setAddingIDs((ids) => [...ids, asset.id]);
    try {
      const wireRef = await AppBindings.ResolveComicMedia(conversationID, asset.id, props.libraryID ?? '');
      commit(addUnplacedImage(docRef.current, normalizeComicRef(wireRef)));
    } catch (error) {
      setPickerError(formatEditorError(error));
    } finally {
      setAddingIDs((ids) => ids.filter((id) => id !== asset.id));
    }
  };

  const imageAssets = mediaAssets;

  // ——— persistence ———

  // persistRevision is the one save door every comic write walks through.
  // For a DETACHED draft the save carries the captured creation context and
  // CREATES the host conversation; the editor adopts its id mid-session and
  // the parent hears onConversationCreated once. Queued like the composer's,
  // so a save racing the birth appends to the conversation the first save
  // created rather than giving birth twice.
  const saveQueueRef = useRef<Promise<unknown>>(Promise.resolve());
  const persistRevision = (): Promise<string> => {
    const run = saveQueueRef.current.catch(() => {}).then(() => persistRevisionNow());
    saveQueueRef.current = run;
    return run;
  };
  const persistRevisionNow = async (): Promise<string> => {
    const hostID = conversationIDRef.current;
    const result = await SaveComicEdit(main.SaveComicEditRequest.createFrom({
      conversationId: hostID,
      sourceArtifactId: activeArtifactID || undefined,
      doc: toWireDoc(docRef.current),
      ...(hostID ? {} : props.handle.draft ? {lifecycle: detachedDraftLifecycle(props.handle.draft)} : {}),
    }));
    const normalized = normalizeComicDoc(result.doc);
    setLog((entries) => [
      {name: normalized.name, pages: normalized.pages.length, at: new Date().toLocaleTimeString(), artifactId: result.artifactId, url: result.url},
      ...entries,
    ]);
    // Re-baseline on exactly what landed (the server's normalization wins).
    setDoc(normalized);
    setBaseline(normalizeComicDoc(normalized));
    docRef.current = normalized;
    setNameDraft(normalized.name);
    setActiveArtifactID(result.artifactId);
    if (!normalized.pages.some((candidate) => candidate.id === activePageID)) {
      setActivePageID(normalized.pages[0]?.id ?? '');
    }
    if (!hostID && result.conversationId) {
      conversationIDRef.current = result.conversationId;
      setConversationID(result.conversationId);
      props.onConversationCreated?.(result.conversationId);
    } else {
      props.onSavedToConversation?.(hostID);
    }
    return result.artifactId;
  };

  const saveDoc = async () => {
    setSaving(true);
    try {
      await persistRevision();
      notifySuccess('Saved to the conversation', {message: docRef.current.name || 'Comic'});
    } catch (error) {
      notifyError("Couldn't save to the conversation", error);
    } finally {
      setSaving(false);
    }
  };

  // loadRevision is the save rows' "Use as source": an earlier revision
  // becomes the editing baseline. The current doc lands on the undo stack
  // first, so picking up an old revision is never destructive — the
  // composer's and the document editors' rule. The snapshot is read BEFORE
  // the stage moves: a functional updater can run at render time, after the
  // revision has taken the stage, and would then push the revision itself.
  const loadRevision = async (artifactID: string) => {
    setLoadingRevision(true);
    try {
      const reloaded = await AppBindings.ResolveComicEditSource(conversationID, artifactID);
      const normalized = normalizeComicDoc(reloaded.doc);
      const previous = docRef.current;
      setUndoStack((stack) => [...stack, previous].slice(-undoLimit));
      setRedoStack([]);
      setDoc(normalized);
      setBaseline(normalizeComicDoc(normalized));
      docRef.current = normalized;
      setActiveArtifactID(reloaded.artifactId ?? artifactID);
      setMissingRefs(new Set(asArray(reloaded.missingRefs)));
      setActivePageID(normalized.pages[0]?.id ?? '');
      setSelection({kind: 'doc'});
    } catch (error) {
      notifyError("Couldn't open that revision", error);
    } finally {
      setLoadingRevision(false);
    }
  };

  const downloadSaved = async (url: string, index: number) => {
    await trackSave('comic project', SaveComic(main.SaveTranscriptRequest.createFrom({
      path: url,
      suggestedName: `${doc.name.replace(/\s+/g, '-').toLowerCase() || 'comic'}-${Date.now()}-${index + 1}`,
    })));
  };

  const [detailsOpen, setDetailsOpen] = useState(false);
  const [publishOpen, setPublishOpen] = useState(false);
  // "Insert publishing page", and the profile manager. The manager opens
  // ABOVE the dialog that asked for it — an unsaved Book Details form or a
  // half-built page keeps its state underneath — so a dialog below it is
  // covered, never closed, and ignores Escape while it is.
  const [insertOpen, setInsertOpen] = useState(false);
  const [profileEditor, setProfileEditor] = useState<{seed: ComicPublishingProfile | null} | null>(null);

  // ——— publishing profiles ———

  const [profiles, setProfiles] = useState<main.ComicProfile[]>([]);
  useEffect(() => {
    let cancelled = false;
    ListComicProfiles()
      .then((list) => {
        if (!cancelled) setProfiles(asArray(list));
      })
      .catch((error) => {
        if (!cancelled) setLoadError(`Loading the publishing profiles failed: ${formatEditorError(error)}`);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  // ——— choosing one image for a dialog ———
  //
  // The dialogs that take an image (a portrait, back-cover artwork, a logo)
  // ask for it through startPick: the editor opens a thumbnail grid above
  // every dialog and resolves with the measured ref — or null when the grid
  // is closed without a choice. The grid is its own small dialog rather than
  // the shared MediaPicker: its rows are ids, and the app-level preview it
  // offers stacks BENEATH a comic modal, so neither would be any use here.
  const [pickerPick, setPickerPick] = useState(false);
  const [pickQuery, setPickQuery] = useState('');
  // The pending chooser's resolver. A ref, not state: the dialog awaiting
  // it holds the promise, and that dialog may unmount before the choice.
  const pickerPickRef = useRef<((ref: ComicMediaRef | null) => void) | null>(null);
  const startPick = (): Promise<ComicMediaRef | null> =>
    new Promise((resolve) => {
      setPickerError('');
      setPickQuery('');
      pickerPickRef.current = resolve;
      setPickerPick(true);
    });
  const endPick = (ref: ComicMediaRef | null) => {
    const resolve = pickerPickRef.current;
    pickerPickRef.current = null;
    setPickerPick(false);
    resolve?.(ref);
  };
  const pickImageAsset = async (asset: main.ConversationAsset) => {
    setPickerError('');
    setAddingIDs((ids) => [...ids, asset.id]);
    try {
      const wireRef = await AppBindings.ResolveComicMedia(conversationID, asset.id, props.libraryID ?? '');
      endPick(normalizeComicRef(wireRef));
    } catch (error) {
      setPickerError(formatEditorError(error));
    } finally {
      setAddingIDs((ids) => ids.filter((id) => id !== asset.id));
    }
  };
  // The grid's candidates: the art tray's images (already measured — they
  // resolve on the spot), then the picker's dual-scope images, newest first,
  // both narrowed by the filter box.
  const pickNeedle = pickQuery.trim().toLowerCase();
  const pickAssets = useMemo(() => {
    const needle = pickQuery.trim().toLowerCase();
    return imageAssets
      .filter((asset) => asset.url && (!needle || [asset.id, asset.conversationTitle ?? '', asset.projectName ?? ''].some((field) => field.toLowerCase().includes(needle))))
      .sort((a, b) => ((a.createdAt ?? '') === (b.createdAt ?? '') ? (a.id < b.id ? 1 : -1) : (a.createdAt ?? '') < (b.createdAt ?? '') ? 1 : -1));
  }, [imageAssets, pickQuery]);
  const pickTray = doc.unplaced.filter((ref) => !pickNeedle || ref.artifactId.toLowerCase().includes(pickNeedle));
  const openProfileEditor = (seed: ComicPublishingProfile | null) => {
    // The covered dialog's control that opened this keeps the focus — hand
    // it back so Enter or Space there does nothing behind the manager.
    (document.activeElement as HTMLElement | null)?.blur?.();
    setProfileEditor({seed});
  };
  const [importingImages, setImportingImages] = useState(false);
  const [dragPageIndex, setDragPageIndex] = useState<number | null>(null);
  const [dragOverPageIndex, setDragOverPageIndex] = useState<number | null>(null);

  // The page strip is one row: once its tabs outgrow the workbench they scroll
  // sideways inside the track under a left/right arrow — one click walks a
  // viewport of tabs — instead of wrapping onto a second line. The
  // add/duplicate/import actions sit after the track, so a long book never
  // scrolls them off its far end.
  const pagesTrackRef = useRef<HTMLDivElement | null>(null);
  // Which arrows exist (the strip only shows them while it overflows) and
  // which are live at the end it is parked at.
  const [pagesScroll, setPagesScroll] = useState({overflowing: false, left: false, right: false});
  // Where the strip was last told to scroll while that smooth scroll is
  // still flying: the next click pages from there, not from the live
  // scrollLeft halfway there, so quick clicks each walk a whole set. It
  // clears on arrival, on a trackpad swipe or click inside the track, and on
  // any page change — the tab edges it was computed against have moved.
  const pagesScrollTargetRef = useRef<number | null>(null);

  const measurePagesScroll = () => {
    const track = pagesTrackRef.current;
    if (!track) return;
    if (pagesScrollTargetRef.current !== null && Math.abs(track.scrollLeft - pagesScrollTargetRef.current) < 1) {
      pagesScrollTargetRef.current = null;
    }
    const max = track.scrollWidth - track.clientWidth;
    const next = {overflowing: max > 1, left: track.scrollLeft > 1, right: track.scrollLeft < max - 1};
    setPagesScroll((current) => (current.overflowing === next.overflowing && current.left === next.left && current.right === next.right ? current : next));
  };
  const releasePagesScroll = () => {
    pagesScrollTargetRef.current = null;
  };
  const scrollPagesTo = (left: number) => {
    const track = pagesTrackRef.current;
    if (!track || Math.abs(track.scrollLeft - left) < 1) return;
    pagesScrollTargetRef.current = left;
    track.scrollTo({left, behavior: 'smooth'});
  };
  // One click moves a set: a viewport of the track from where the last click
  // landed, snapped DOWN to a tab's left edge (the page number leads each
  // tab, so a tab sliced at the leading edge would lose its number) and flush
  // with whichever end of the strip it reaches.
  const scrollPages = (direction: -1 | 1) => {
    const track = pagesTrackRef.current;
    if (!track) return;
    const max = track.scrollWidth - track.clientWidth;
    const raw = Math.min(max, Math.max(0, (pagesScrollTargetRef.current ?? track.scrollLeft) + direction * track.clientWidth));
    let left = raw;
    if (raw > 0 && raw < max) {
      const origin = track.getBoundingClientRect().left - track.scrollLeft;
      for (const tab of track.children) {
        const start = tab.getBoundingClientRect().left - origin;
        if (start > raw + 0.5) break;
        left = start;
      }
    }
    scrollPagesTo(left);
  };
  // The arrows follow the strip's geometry: the track's own width (a window
  // resize, the arrows mounting, an action's label changing) and the tabs it
  // holds (a page added, removed, or renamed).
  useLayoutEffect(() => {
    const track = pagesTrackRef.current;
    if (!track) return;
    measurePagesScroll();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measurePagesScroll);
    observer.observe(track);
    return () => observer.disconnect();
  }, []);
  useLayoutEffect(() => {
    releasePagesScroll();
    measurePagesScroll();
  }, [doc.pages]);
  // A page chosen from off-screen — the [ and ] shortcuts, a page just added
  // or duplicated — scrolls its tab into view; one already in view never
  // moves the strip. A contained scroll on the track alone (scrollIntoView
  // also nudges every overflow ancestor, the image editor's rule). Keyed on
  // the active id alone: a page already on screen must not pull the strip
  // back on every panel edit.
  useLayoutEffect(() => {
    const track = pagesTrackRef.current;
    const index = page ? doc.pages.findIndex((candidate) => candidate.id === page.id) : -1;
    const tab = track && index >= 0 ? track.children[index] : undefined;
    if (!track || !tab) return;
    const trackRect = track.getBoundingClientRect();
    const tabRect = tab.getBoundingClientRect();
    if (tabRect.left < trackRect.left) {
      scrollPagesTo(track.scrollLeft - (trackRect.left - tabRect.left));
    } else if (tabRect.right > trackRect.right) {
      scrollPagesTo(track.scrollLeft + (tabRect.right - trackRect.right));
    }
  }, [page?.id]);
  const [publishOp, setPublishOp] = useState<main.ComicExportOperation | null>(null);
  const [publishBusy, setPublishBusy] = useState(false);
  const [publishError, setPublishError] = useState('');
  const publishOpStatusRef = useRef<string>('');
  const comicFontDataURLRef = useRef<string>('');

  useEffect(() => {
    const onUpdate = (op: main.ComicExportOperation) => {
      if (!op || op.conversationId !== conversationIDRef.current) {
        return;
      }
      publishOpStatusRef.current = op.status;
      setPublishOp(op);
    };
    const off = EventsOn('atelier:comic-export', onUpdate);
    if (conversationID) {
      ListComicExports(conversationID)
        .then((ops) => {
          if (Array.isArray(ops) && ops.length > 0) {
            publishOpStatusRef.current = ops[0].status;
            setPublishOp(ops[0]);
          }
        })
        .catch(() => {});
    }
    return off;
  }, [conversationID]);

  const loadComicFontDataURL = async (): Promise<string> => {
    if (comicFontDataURLRef.current) {
      return comicFontDataURLRef.current;
    }
    const response = await fetch(comicFontURL);
    if (!response.ok) {
      return '';
    }
    const blob = await response.blob();
    const dataURL = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(String(reader.result));
      reader.onerror = () => reject(new Error('could not read bundled font'));
      reader.readAsDataURL(blob);
    });
    comicFontDataURLRef.current = dataURL;
    return dataURL;
  };

  const buildComicExportSVGStyle = (fontDataURL: string) => `
${fontDataURL ? `@font-face{font-family:"Comic Neue";src:url("${fontDataURL}") format("truetype");font-weight:700;font-style:normal}` : ''}
.comic-page-bg{fill:#ffffff}
.comic-panel-bg{fill:#f4f4f0}
.comic-panel-bg.selected{fill:#f4f4f0}
.comic-panel-border{fill:none;stroke:#111111;stroke-linejoin:miter}
.comic-text-shape{fill:#ffffff;stroke:#111111;stroke-width:3;stroke-linejoin:round}
.comic-text-content{font-family:"Comic Neue","Helvetica Neue",Arial,sans-serif;font-weight:700;fill:#111111;text-anchor:middle;dominant-baseline:central}
.comic-text-plain .comic-text-content{paint-order:stroke;stroke:#ffffff;stroke-linejoin:round;stroke-linecap:round}
`;

  // rasterizePagePNG serializes the live page SVG (editing chrome stripped,
  // panel art and the bundled lettering font inlined as data URLs) and
  // rasterizes it through a canvas at the requested pixel dimensions (or 2×
  // page width by default). The plain-text hit box is chrome like the handles:
  // invisible on the page, and never in an export.
  const panelArtDataURLCache = useRef(new Map<string, string>());
  const rasterizePagePNG = async (targetWidth?: number, targetHeight?: number): Promise<string> => {
    const svg = svgRef.current;
    if (!svg) {
      throw new Error('no page is on the stage');
    }
    const clone = svg.cloneNode(true) as SVGSVGElement;
    clone.querySelectorAll('.comic-vertex, .comic-edge-midpoint, .comic-tail-handle, .comic-rect-preview, .comic-polygon-preview, .comic-text-hit').forEach((node) => node.remove());
    const imageNodes = Array.from(clone.querySelectorAll('image'));
    const [fontDataURL] = await Promise.all([
      loadComicFontDataURL().catch(() => ''),
      ...imageNodes.map(async (node) => {
        const href = node.getAttribute('href') || node.getAttribute('xlink:href') || '';
        if (!href || href.startsWith('data:')) {
          return;
        }
        let dataURL = panelArtDataURLCache.current.get(href);
        if (!dataURL) {
          const response = await fetch(href);
          if (!response.ok) {
            return; // a missing file leaves the panel empty, the editor's own missing state
          }
          const blob = await response.blob();
          dataURL = await new Promise<string>((resolve, reject) => {
            const reader = new FileReader();
            reader.onload = () => resolve(String(reader.result));
            reader.onerror = () => reject(new Error('the panel art could not be read'));
            reader.readAsDataURL(blob);
          });
          panelArtDataURLCache.current.set(href, dataURL);
        }
        node.setAttribute('href', dataURL);
        node.setAttributeNS('http://www.w3.org/1999/xlink', 'xlink:href', dataURL);
      }),
    ]);
    clone.setAttribute('xmlns', 'http://www.w3.org/2000/svg');
    const width = targetWidth && targetWidth > 0 ? targetWidth : pageSize.width * 2;
    const height = targetHeight && targetHeight > 0 ? targetHeight : pageSize.height * 2;
    clone.setAttribute('width', String(width));
    clone.setAttribute('height', String(height));
    const style = document.createElementNS('http://www.w3.org/2000/svg', 'style');
    style.textContent = buildComicExportSVGStyle(fontDataURL);
    clone.insertBefore(style, clone.firstChild);
    const xml = new XMLSerializer().serializeToString(clone);
    const image = new Image();
    await new Promise<void>((resolve, reject) => {
      image.onload = () => resolve();
      image.onerror = () => reject(new Error('the page could not be rasterized'));
      image.src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(xml);
    });
    const canvas = document.createElement('canvas');
    canvas.width = width;
    canvas.height = height;
    const ctx = canvas.getContext('2d');
    if (!ctx) {
      throw new Error('the page could not be rasterized');
    }
    ctx.fillStyle = '#ffffff';
    ctx.fillRect(0, 0, width, height);
    ctx.drawImage(image, 0, 0, width, height);
    const dataURL = canvas.toDataURL('image/png');
    return dataURL.substring(dataURL.indexOf(',') + 1);
  };

  // waitForStagePage waits until React commits the requested page onto svgRef
  // plus two paint frames so the viewBox and panel geometry match it.
  const waitForStagePage = async (pageID: string): Promise<void> => {
    const deadline = Date.now() + 5000;
    while (Date.now() < deadline) {
      if (svgRef.current?.dataset.pageId === pageID) {
        await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
        return;
      }
      await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    }
    throw new Error(`stage did not switch to page ${pageID}`);
  };

  // ——— the front cover at bookstore size ———
  //
  // The thumbnail a store listing shows. The stage is always page-sized, so
  // "does the title still read when the cover is two centimetres tall?" has
  // no answer on it; this answers. Re-rendered a moment after each edit to
  // the cover settles (three pixels per displayed pixel, for a retina screen).
  const coverThumbWidth = 360;
  const coverIsOnStage = page?.role === comicRoleFrontCover;
  const [coverThumb, setCoverThumb] = useState('');
  useEffect(() => {
    if (!coverIsOnStage) {
      setCoverThumb('');
      return;
    }
    let cancelled = false;
    const timer = window.setTimeout(() => {
      rasterizePagePNG(coverThumbWidth, Math.round((coverThumbWidth * pageSize.height) / pageSize.width))
        .then((png) => {
          if (!cancelled) setCoverThumb(`data:image/png;base64,${png}`);
        })
        .catch(() => {
          if (!cancelled) setCoverThumb('');
        });
    }, 250);
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
    // page is the dependency: an edit to the cover on stage is a new page
    // object, an edit anywhere else leaves this one's identity alone.
  }, [coverIsOnStage, page]);

  const importDiskImages = async (asPages: boolean) => {
    if (importingImages) return;
    setImportingImages(true);
    try {
      const result = await ImportComicImages(main.SeedComicRequest.createFrom({
        conversationId: conversationIDRef.current,
        libraryId: props.libraryID ?? '',
      }));
      const refs = asArray(result?.refs).map(normalizeComicRef);
      if (refs.length > 0) {
        if (asPages) {
          const prevCount = docRef.current.pages.length;
          const previous = docRef.current;
          const next = addImagePages(previous, refs, 'original', 'contain');
          commit(next);
          if (next.pages.length > prevCount) {
            const firstNew = firstAddedPageID(previous, next);
            if (firstNew) setActivePageID(firstNew);
          }
          notifySuccess('Imported pages', {message: `Added ${refs.length} image ${refs.length === 1 ? 'page' : 'pages'}.`});
        } else {
          let next = docRef.current;
          for (const ref of refs) {
            next = addUnplacedImage(next, ref);
          }
          commit(next);
          notifySuccess('Imported art', {message: `Added ${refs.length} ${refs.length === 1 ? 'image' : 'images'} to the art tray.`});
        }
        if (result?.wroteToConversation) {
          props.onSavedToConversation?.(conversationIDRef.current);
        }
      }
      const warnings = asArray(result?.warnings);
      if (warnings.length > 0) {
        notifyError('Some images were skipped', warnings.join('\n'));
      }
    } catch (error) {
      notifyError("Couldn't import images", error);
    } finally {
      setImportingImages(false);
    }
  };

  const startPublishingExport = async (options: ComicPublishOptions) => {
    setPublishBusy(true);
    setPublishError('');
    const originalPageID = activePageID;
    try {
      let revisionID = activeArtifactID;
      if (dirty || !revisionID) {
        revisionID = await persistRevision();
      }
      const op = await SubmitComicExport(main.ComicExportRequest.createFrom({
        conversationId: conversationIDRef.current,
        artifactId: revisionID,
        formats: options.formats,
        outputDir: options.outputDir,
        baseName: options.baseName,
        overwrite: options.overwrite,
        longEdge: options.longEdge,
        jpegQuality: options.jpegQuality,
        coverPreset: options.coverPreset,
        coverFormat: options.coverFormat,
        allowUpscale: options.allowUpscale,
        pageFormat: options.pageFormat,
        includeCover: options.includeCover,
        omitTranscripts: options.omitTranscripts,
        print: options.print ?? undefined,
      }));
      publishOpStatusRef.current = op.status;
      setPublishOp(op);

      const owed = asArray(op.renders);
      for (const render of owed) {
        if (
          publishOpStatusRef.current === 'cancelled' ||
          publishOpStatusRef.current === 'failed' ||
          publishOpStatusRef.current === 'completed'
        ) {
          break;
        }
        setActivePageID(render.pageId);
        await waitForStagePage(render.pageId);
        const pngBase64 = await rasterizePagePNG(render.width, render.height);
        const updated = await SubmitComicExportPage(op.id, render.id, render.width, render.height, pngBase64);
        publishOpStatusRef.current = updated.status;
        setPublishOp(updated);
      }
    } catch (error) {
      setPublishError(formatEditorError(error));
    } finally {
      if (originalPageID) {
        setActivePageID(originalPageID);
      }
      setPublishBusy(false);
    }
  };

  // exportPDF pins a revision first (the composer's EX-04 rule — saving the
  // working book when anything is unsaved), then renders THAT revision and
  // opens the save dialog. The save step's failure toasts its own outcome
  // and stands the export down; trackSave owns the dialog's whole outcome.
  const exportPDF = async () => {
    setExporting(true);
    try {
      let revisionID = activeArtifactID;
      if (dirty || !revisionID) {
        try {
          revisionID = await persistRevision();
        } catch (error) {
          notifyError("Couldn't save the comic", error);
          return;
        }
      }
      const chosen = await trackSave('PDF', ExportComicPDF(conversationIDRef.current, revisionID));
      if (!chosen) {
        return; // the save dialog was cancelled — nothing was exported
      }
      setExportsLog((entries) => [
        {
          label: `PDF · ${doc.name}`,
          at: new Date().toLocaleTimeString(),
          detail: chosen,
          path: chosen,
          fileName: `${doc.name.replace(/\s+/g, '-').toLowerCase() || 'comic'}.pdf`,
        },
        ...entries,
      ]);
    } finally {
      setExporting(false);
    }
  };

  // exportPagePNG rasterizes the CURRENT page and adopts it into the
  // conversation as an image artifact — the piece that lets a rendered page
  // flow back into chat like any generation.
  const exportPagePNG = async () => {
    if (!page) {
      return;
    }
    setExporting(true);
    try {
      let revisionID = activeArtifactID;
      if (dirty || !revisionID) {
        try {
          revisionID = await persistRevision();
        } catch (error) {
          notifyError("Couldn't save the comic", error);
          return;
        }
      }
      const pngBase64 = await rasterizePagePNG();
      const pageIndex = doc.pages.findIndex((candidate) => candidate.id === page.id) + 1;
      const adopted = await AdoptComicPagePNG(main.AdoptComicPagePNGRequest.createFrom({
        conversationId: conversationIDRef.current,
        name: doc.name,
        revisionArtifactId: revisionID || undefined,
        pageLabel: String(pageIndex),
        pngBase64,
      }));
      setExportsLog((entries) => [
        {
          label: `Page ${pageIndex} PNG · ${doc.name}`,
          at: new Date().toLocaleTimeString(),
          detail: 'adopted into the conversation as an image artifact',
          url: adopted.url,
          fileName: `${doc.name.replace(/\s+/g, '-').toLowerCase() || 'comic'}-page-${pageIndex}`,
        },
        ...entries,
      ]);
      props.onSavedToConversation?.(conversationIDRef.current);
      notifySuccess('Added to the conversation', {message: `Page ${pageIndex} image`});
    } catch (error) {
      notifyError("Couldn't add the page image", error);
    } finally {
      setExporting(false);
    }
  };

  // ——— derived render values ———

  const gridStamp = (rows: number, cols: number) => {
    if (!page) {
      return;
    }
    let next = docRef.current;
    for (const ring of comicGridPanels(rows, cols, docRef.current.style.gutter)) {
      next = addPanel(next, page.id, ring);
    }
    commit(next);
    setSelection({kind: 'doc'});
  };

  const missingInPanel = selectedPanel?.image ? missingRefs.has(selectedPanel.image.ref.artifactId) : false;

  // What "Add title & credits" would lay on the front cover right now,
  // computed before the click: the button shows only while something is
  // missing, and the note in its place says why there is nothing to add.
  const coverPreview = useMemo(() => (page?.role === comicRoleFrontCover ? addComicCoverText(doc) : null), [doc, page]);

  // renderText draws one lettering element — shape (balloon ellipse,
  // caption rect, burst star) under wrapped centered text; a selected
  // element shows corner resize handles and, for a balloon, the draggable
  // tail tip. The tail triangle renders UNDER the bubble so its base edge
  // never shows.
  const renderText = (text: ComicText) => {
    const W = pageSize.width;
    const H = pageSize.height;
    const bx = text.x * W;
    const by = text.y * H;
    const bw = text.width * W;
    const bh = text.height * H;
    const selected = selection.kind === 'text' && selection.textID === text.id;
    const fontPx = text.size * W * 0.022;
    const lines = comicWrapText(text.text, bw * 0.82, fontPx);
    const lineHeight = fontPx * 1.15;
    const burstPoints = text.kind === 'sfx' ? comicSFXPoints(text).map((point) => `${(point.x * W).toFixed(2)},${(point.y * H).toFixed(2)}`).join(' ') : '';
    const tailBase = text.kind === 'balloon' && text.tail ? comicBalloonTailBase(text) : null;
    const title = text.text || textKindEmptyTitles[text.kind];
    const plain = text.kind === 'plain';
    return (
      <g key={text.id} className={`comic-text comic-text-${text.kind}${selected ? ' selected' : ''}`}>
        {tailBase && text.tail ? (
          <polygon
            points={`${text.tail.x * W},${text.tail.y * H} ${(tailBase.a.x * W).toFixed(2)},${(tailBase.a.y * H).toFixed(2)} ${(tailBase.b.x * W).toFixed(2)},${(tailBase.b.y * H).toFixed(2)}`}
            className="comic-text-shape"
            style={{pointerEvents: 'none'}}
          />
        ) : null}
        {plain ? (
          // Plain text has no box to catch a click: a transparent rectangle
          // over its bounds is the pointer's target (a dashed outline once
          // selected) — editing chrome, dropped from every export.
          <rect x={bx} y={by} width={bw} height={bh} className="comic-text-hit" onPointerDown={(event) => beginTextDrag(event, text)}>
            <title>{title}</title>
          </rect>
        ) : text.kind === 'caption' ? (
          <rect x={bx} y={by} width={bw} height={bh} className="comic-text-shape" onPointerDown={(event) => beginTextDrag(event, text)}>
            <title>{title}</title>
          </rect>
        ) : text.kind === 'sfx' ? (
          <polygon points={burstPoints} className="comic-text-shape" onPointerDown={(event) => beginTextDrag(event, text)}>
            <title>{title}</title>
          </polygon>
        ) : (
          <ellipse cx={bx + bw / 2} cy={by + bh / 2} rx={bw / 2} ry={bh / 2} className="comic-text-shape" onPointerDown={(event) => beginTextDrag(event, text)}>
            <title>{title}</title>
          </ellipse>
        )}
        <text
          x={bx + bw / 2}
          y={by + bh / 2}
          className="comic-text-content"
          style={{
            fontSize: fontPx,
            pointerEvents: 'none',
            // Plain text reads over any art through a white outline drawn
            // under the fill — the PDF writer's halo (comic_export.go), in
            // its SVG spelling.
            ...(plain ? {paintOrder: 'stroke', stroke: '#ffffff', strokeWidth: fontPx * comicPlainOutlineEm, strokeLinejoin: 'round', strokeLinecap: 'round'} : {}),
          }}
        >
          {lines.map((line, index) => (
            <tspan key={index} x={bx + bw / 2} dy={index === 0 ? (-(lines.length - 1) / 2) * lineHeight : lineHeight}>{line || ' '}</tspan>
          ))}
        </text>
        {selected ? (
          <>
            {([['nw', bx, by], ['ne', bx + bw, by], ['sw', bx, by + bh], ['se', bx + bw, by + bh]] as const).map(([corner, hx, hy]) => (
              <circle key={corner} cx={hx} cy={hy} r={7} className="comic-vertex" onPointerDown={(event) => beginTextResize(event, text, corner)} />
            ))}
            {text.tail ? (
              <circle cx={text.tail.x * W} cy={text.tail.y * H} r={8} className="comic-tail-handle" onPointerDown={(event) => beginTailDrag(event, text.id)}>
                <title>Drag to aim the tail at the speaker</title>
              </circle>
            ) : null}
          </>
        ) : null}
      </g>
    );
  };

  const renderPanel = (panel: (typeof page.panels)[number]) => {
    const points = comicPolygonPointsString(panel.points, pageSize.width, pageSize.height);
    const selected = selection.kind === 'panel' && selection.panelID === panel.id;
    const missing = panel.image ? missingRefs.has(panel.image.ref.artifactId) : false;
    return (
      <g key={panel.id}>
        {panel.image ? (
          <defs>
            <clipPath id={`comic-clip-${panel.id}`}>
              <polygon points={points} />
            </clipPath>
          </defs>
        ) : null}
        <polygon
          points={points}
          className={`comic-panel-bg${selected ? ' selected' : ''}${missing ? ' missing' : ''}`}
          onPointerDown={(event) => beginPanelDrag(event, panel.id, event.altKey)}
          onDoubleClick={(event) => {
            if (tool !== 'select' || props.suspended) return;
            // A double-click on the frame inserts a vertex at the nearest
            // edge midpoint (the irregular-panel affordance).
            const point = clientToPage(event.clientX, event.clientY);
            let best = -1;
            let bestDistance = Infinity;
            panel.points.forEach((a, index) => {
              const b = panel.points[(index + 1) % panel.points.length];
              const mx = (a.x + b.x) / 2;
              const my = (a.y + b.y) / 2;
              const distance = Math.hypot((point.x - mx) * pageSize.width, (point.y - my) * pageSize.height);
              if (distance < bestDistance) {
                bestDistance = distance;
                best = index;
              }
            });
            if (best >= 0 && bestDistance <= 24) {
              insertVertex(panel.id, best);
            }
          }}
        >
          <title>{panel.image ? panel.image.ref.artifactId : 'Empty panel — drag art from the tray'}</title>
        </polygon>
        {panel.image && !missing ? (() => {
          const placement = comicImagePlacement(panel.points, panel.image.ref.width, panel.image.ref.height, panel.image.fit, panel.image.focusX, panel.image.focusY, panel.image.zoom, pageSize.width, pageSize.height);
          return (
            <image
              href={artifactImageURL(panel.image.ref)}
              x={placement.x}
              y={placement.y}
              width={placement.width}
              height={placement.height}
              clipPath={`url(#comic-clip-${panel.id})`}
              preserveAspectRatio="none"
              style={{pointerEvents: 'none'}}
            />
          );
        })() : null}
        <polygon points={points} className={`comic-panel-border${missing ? ' missing' : ''}`} style={{strokeWidth: doc.style.border * pageSize.width, pointerEvents: 'none'}} />
        {selected ? (
          <>
            {panel.points.map((point, index) => (
              <circle
                key={index}
                cx={point.x * pageSize.width}
                cy={point.y * pageSize.height}
                r={7}
                className="comic-vertex"
                onPointerDown={(event) => beginVertexDrag(event, panel.id, index)}
                onClick={(event) => {
                  if (event.altKey) {
                    deleteVertex(panel.id, index);
                  }
                }}
              >
                <title>Drag to move the corner · ⌥-click to delete</title>
              </circle>
            ))}
            {panel.points.map((a, index) => {
              const b = panel.points[(index + 1) % panel.points.length];
              return (
                <circle
                  key={`edge-${index}`}
                  cx={((a.x + b.x) / 2) * pageSize.width}
                  cy={((a.y + b.y) / 2) * pageSize.height}
                  r={5}
                  className="comic-edge-midpoint"
                  onClick={() => tool === 'select' && insertVertex(panel.id, index)}
                >
                  <title>Click to add a corner here</title>
                </circle>
              );
            })}
          </>
        ) : null}
      </g>
    );
  };

  const rectPreview = drag?.kind === 'rect' && cursorPage ? (
    <rect
      x={Math.min(drag.start.x, cursorPage.x) * pageSize.width}
      y={Math.min(drag.start.y, cursorPage.y) * pageSize.height}
      width={Math.abs(cursorPage.x - drag.start.x) * pageSize.width}
      height={Math.abs(cursorPage.y - drag.start.y) * pageSize.height}
      className="comic-rect-preview"
    />
  ) : null;

  const polygonPreview = tool === 'polygon' && draftPoints.length > 0 ? (
    <g style={{pointerEvents: 'none'}}>
      <polygon
        points={draftPoints.concat(cursorPage && draftPoints.length >= 2 ? [cursorPage] : []).map((point) => `${point.x * pageSize.width},${point.y * pageSize.height}`).join(' ')}
        className="comic-polygon-preview"
      />
      {draftPoints.map((point, index) => (
        <circle key={index} cx={point.x * pageSize.width} cy={point.y * pageSize.height} r={index === 0 && draftPoints.length >= 3 ? 9 : 5} className={index === 0 && draftPoints.length >= 3 ? 'comic-vertex first' : 'comic-vertex'} />
      ))}
    </g>
  ) : null;

  return (
    <section className="comic-editor">
      <EditorHeader
        title={doc.name}
        parentAvailable={!!conversationID}
        parentConversationID={conversationID}
        busyLabel={saving ? 'Saving…' : loadingRevision ? 'Loading…' : ''}
        onClose={props.onClose}
        onOpenParent={props.onOpenParent}
      />
      <div className="comic-toolbar">
        <input
          className="comic-name"
          value={nameDraft}
          onChange={(event) => {
            setNameDraft(event.target.value);
            commit(renameComic(docRef.current, event.target.value));
          }}
          onBlur={() => setNameDraft(doc.name)}
          aria-label="Comic name"
        />
        <span className="comic-summary">{comicDocSummary(doc)}</span>
        <div className="comic-toolbar-spacer" />
        <div className="comic-tools" role="group" aria-label="Panel tools">
          <button type="button" className={tool === 'select' ? 'active' : ''} title="Select and shape panels (⌥-drag inside a cover panel pans the crop)" onClick={() => cancelDraft()}>Select</button>
          <button type="button" className={tool === 'rect' ? 'active' : ''} title="Drag on the page to draw a rectangular panel" onClick={() => {setDraftPoints([]); setTool('rect');}}>Rect</button>
          <button type="button" className={tool === 'polygon' ? 'active' : ''} title="Click to place corners; click the first corner or press Enter to close" onClick={() => {setDraftPoints([]); setTool('polygon');}}>Pen</button>
        </div>
        <div className="comic-tools" role="group" aria-label="Grid stamps">
          {([[1, 2], [2, 2], [2, 3], [3, 3]] as const).map(([rows, cols]) => (
            <button key={`${rows}x${cols}`} type="button" title={`Stamp a ${rows}×${cols} grid of panels`} onClick={() => gridStamp(rows, cols)}>
              {rows}×{cols}
            </button>
          ))}
        </div>
        <div className="comic-tools" role="group" aria-label="Lettering">
          {comicTextKinds.map((kind) => {
            const label = textKindTitles[kind];
            const Icon = textKindIcons[kind];
            return (
              <button
                key={kind}
                type="button"
                className="comic-tool-icon"
                disabled={!page || page.texts.length >= 20}
                title={label}
                aria-label={label}
                onClick={() => addLettering(kind)}
              >
                <Icon />
              </button>
            );
          })}
        </div>
        <button type="button" className="comic-tool" disabled={tool !== 'select' && draftPoints.length === 0} title="Back to selecting (Esc also works)" onClick={() => cancelDraft()}>Done</button>
        <div className="comic-toolbar-spacer" />
        <button type="button" onClick={undo} disabled={!undoStack.length} title="Undo (⌘Z)">↺</button>
        <button type="button" onClick={redo} disabled={!redoStack.length} title="Redo (⇧⌘Z)">↻</button>
        <button type="button" title="Edit title, author, reading direction, ISBN, and bookstore metadata" onClick={() => setDetailsOpen(true)}>Details…</button>
        <button type="button" title="Export bookstore-ready EPUB 3, PDF, CBZ, page images, or cover" onClick={() => {setPublishError(''); setPublishOpen(true);}}>Publish…</button>
        <button type="button" className="editor-generate" disabled={saving || problems.length > 0} title={problems.length > 0 ? problems[0] : 'Save the working book as a new revision on the conversation'} onClick={() => void saveDoc()}>
          {saving ? 'Saving…' : activeArtifactID ? 'Save revision' : 'Save to conversation'}
        </button>
      </div>
      {problems.length > 0 ? (
        <div className="comic-warning">
          {problems.slice(0, 3).map((problem, index) => (
            <div key={index}>{problem}</div>
          ))}
        </div>
      ) : null}
      {missingRefs.size > 0 ? (
        <div className="comic-warning">
          {Array.from(missingRefs).map((id) => (
            <div key={id}>The file for {id} is missing on disk — its panels render empty until the asset is restored.</div>
          ))}
        </div>
      ) : null}
      {asArray(source.warnings).length > 0 && log.length === 0 && !activeArtifactID ? (
        <div className="comic-seed-warnings">
          {asArray(source.warnings).map((warning, index) => (
            <div key={index}>{warning}</div>
          ))}
        </div>
      ) : null}
      <div className="comic-editor-main">
        <div className="comic-workbench">
          <div className="comic-pages">
            {pagesScroll.overflowing ? (
              <button type="button" className="comic-page-scroll" disabled={!pagesScroll.left} title="Previous pages" onClick={() => scrollPages(-1)}>
                <ChevronIcon back />
              </button>
            ) : null}
            <div className="comic-page-track" role="tablist" aria-label="Pages" ref={pagesTrackRef} onScroll={measurePagesScroll} onWheel={releasePagesScroll} onPointerDown={releasePagesScroll}>
              {doc.pages.map((candidate, index) => (
                <div
                  key={candidate.id}
                  draggable={candidate.role === ''}
                  onDragStart={() => {
                    if (candidate.role === '') setDragPageIndex(index);
                  }}
                  onDragOver={(event) => {
                    if (dragPageIndex !== null && dragPageIndex !== index) {
                      event.preventDefault();
                      setDragOverPageIndex(index);
                    }
                  }}
                  onDragLeave={() => {
                    if (dragOverPageIndex === index) setDragOverPageIndex(null);
                  }}
                  onDrop={(event) => {
                    event.preventDefault();
                    if (dragPageIndex !== null && dragPageIndex !== index) {
                      commit(reorderPage(docRef.current, dragPageIndex, index));
                    }
                    setDragPageIndex(null);
                    setDragOverPageIndex(null);
                  }}
                  onDragEnd={() => {
                    setDragPageIndex(null);
                    setDragOverPageIndex(null);
                  }}
                  className={`comic-page-tab section-${comicPageSection(candidate)}${candidate.id === page?.id ? ' active' : ''}${dragOverPageIndex === index ? ' drag-over' : ''}`}
                >
                  <button type="button" role="tab" aria-selected={candidate.id === page?.id} title={pageTabTitle(candidate)} onClick={() => {setActivePageID(candidate.id); setSelection({kind: 'doc'}); setDraftPoints([]);}}>
                    {index + 1} · {comicPageAspect(candidate).name === 'custom' ? `${comicPageAspect(candidate).ratio.toFixed(2)}` : comicPageAspect(candidate).name}
                    {candidate.role === comicRoleFrontCover ? <span className="comic-role-badge">Front</span> : null}
                    {candidate.role === comicRoleBackCover ? <span className="comic-role-badge">Back</span> : null}
                    {!candidate.role && comicPageTypeKnown(candidate.type) ? <span className="comic-type-badge">{comicPageTypeInfo(candidate.type).label}</span> : null}
                  </button>
                  {doc.pages.length > 1 ? (
                    <button type="button" className="comic-page-tab-remove" title={`Delete page ${index + 1}`} onClick={() => {commit(removePage(docRef.current, candidate.id)); if (activePageID === candidate.id) setActivePageID(docRef.current.pages[0]?.id ?? '');}}>×</button>
                  ) : null}
                </div>
              ))}
            </div>
            {pagesScroll.overflowing ? (
              <button type="button" className="comic-page-scroll" disabled={!pagesScroll.right} title="Next pages" onClick={() => scrollPages(1)}>
                <ChevronIcon />
              </button>
            ) : null}
            <button type="button" className="comic-page-add" title="Add a page" disabled={doc.pages.length >= comicMaxPages} onClick={() => {const previous = docRef.current; const next = addPage(previous); commit(next); setActivePageID(firstAddedPageID(previous, next) ?? next.pages[next.pages.length - 1].id); setSelection({kind: 'doc'});}}>＋</button>
            <button type="button" className="comic-page-add" title="Duplicate this page" disabled={!page || doc.pages.length >= comicMaxPages} onClick={() => {if (page) {const previous = docRef.current; const next = duplicatePage(previous, page.id); commit(next); setActivePageID(firstAddedPageID(previous, next) ?? page.id);}}}>⧉</button>
            <button type="button" className="comic-page-add" title="Import images from disk as one page per image" disabled={importingImages || doc.pages.length >= comicMaxPages} onClick={() => void importDiskImages(true)}>
              {importingImages ? 'Importing…' : 'Import pages…'}
            </button>
            <button type="button" className="comic-page-add" title="Insert a title & copyright page, a dedication, about the creator, a character introduction, more adventures, or a back cover — laid out from Book Details and placed where the book keeps that kind of page" onClick={() => setInsertOpen(true)}>
              Publishing page…
            </button>
          </div>
          <div className="comic-stage">
            {page ? (
              <div className="comic-page-frame" style={{aspectRatio: `${pageSize.width} / ${pageSize.height}`}}>
                <svg
                  ref={svgRef}
                  data-page-id={page.id}
                  className={`comic-page-svg tool-${tool}`}
                  viewBox={`0 0 ${pageSize.width} ${pageSize.height}`}
                  onPointerDown={(event) => {
                    if (event.button !== 0) return;
                    if (tool === 'rect') {
                      dragChangedRef.current = false;
                      setDrag({kind: 'rect', start: clientToPage(event.clientX, event.clientY)});
                      setCursorPage(clientToPage(event.clientX, event.clientY));
                    } else if (tool === 'polygon') {
                      placePolygonPoint(event);
                    } else {
                      setSelection({kind: 'doc'});
                    }
                  }}
                  onDoubleClick={(event) => {
                    if (tool === 'polygon' && draftPoints.length >= 3) {
                      event.preventDefault();
                      closePolygonDraft();
                    }
                  }}
                  onPointerMove={(event) => {
                    if (tool === 'polygon' || drag?.kind === 'rect') {
                      setCursorPage(clientToPage(event.clientX, event.clientY));
                    }
                  }}
                >
                  <rect x={0} y={0} width={pageSize.width} height={pageSize.height} className="comic-page-bg" />
                  {page.panels.map(renderPanel)}
                  {page.texts.map(renderText)}
                  {rectPreview}
                  {polygonPreview}
                </svg>
              </div>
            ) : (
              <div className="comic-stage-empty">This book has no pages.</div>
            )}
            <div className="comic-tray" aria-label="Unplaced art">
              <div className="comic-tray-head">
                <span>Art tray</span>
                <div className="comic-tools">
                  <button type="button" disabled={importingImages} onClick={() => void importDiskImages(false)} title="Import image files from disk into the art tray">Import…</button>
                  <button type="button" onClick={() => setPickerOpen(true)} title="Add images from the conversation or its library">＋ Add art</button>
                </div>
              </div>
              {doc.unplaced.length === 0 ? (
                <p className="comic-tray-empty">No art yet — picked images wait here until a panel takes them.</p>
              ) : (
                <div className="comic-tray-items">
                  {doc.unplaced.map((ref) => (
                    <div
                      key={ref.artifactId}
                      className={`comic-tray-item${trayDrag?.ref.artifactId === ref.artifactId ? ' dragging' : ''}`}
                      title={`${ref.artifactId} · ${ref.width}×${ref.height} — drag onto the page, or click to fill the selected panel`}
                      onPointerDown={(event) => {
                        if (event.button !== 0 || props.suspended) return;
                        event.preventDefault();
                        setTrayDrag({ref, client: {x: event.clientX, y: event.clientY}});
                      }}
                    >
                      <img src={artifactImageURL(ref)} alt={ref.artifactId} draggable={false} />
                      <span>{ref.artifactId.slice(0, 10)}</span>
                      <button
                        type="button"
                        className="comic-tray-remove"
                        title="Remove from the tray (panels keep their copies)"
                        onClick={(event) => {
                          event.stopPropagation();
                          commit(removeUnplacedImage(docRef.current, ref.artifactId));
                        }}
                      >
                        ×
                      </button>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        </div>
        <aside className="comic-inspector">
          {pickerOpen ? (
            <MediaPicker
              assets={imageAssets}
              editedConversationID={conversationID}
              kinds={['image']}
              refCounts={refCounts}
              busyIDs={addingIDs}
              error={pickerError}
              ariaLabel="Add art to the comic"
              emptyText="No images found — attach or generate art in the conversation first (HEIC/AVIF sources need convert_image first)."
              refNoun="comic"
              onAdd={(asset) => void addMedia(asset)}
              onPreview={props.onPreview}
              onClose={() => setPickerOpen(false)}
            />
          ) : null}
          {selection.kind === 'text' && selectedText ? (
            <>
              <strong>Lettering</strong>
              <div className="comic-field-row">
                <label className="comic-field" title="Balloon = speech, caption = narration, burst = a sound effect, plain = letters with a white outline and no box (a title, a credit, a copyright line)">
                  <span>Kind</span>
                  <select value={comicTextKinds.includes(selectedText.kind) ? selectedText.kind : 'balloon'} onChange={(event) => commit(setTextKind(docRef.current, selectedText.id, event.target.value as ComicTextKind))}>
                    {comicTextKinds.map((kind) => (
                      <option key={kind} value={kind}>{textKindLabels[kind]}</option>
                    ))}
                  </select>
                </label>
              </div>
              <label className="comic-field" title="What the element says — Enter wraps, the box auto-centers the lines">
                <span>Text</span>
                <textarea
                  rows={3}
                  value={selectedText.text}
                  onChange={(event) => applyLive(setTextContent(docRef.current, selectedText.id, event.target.value))}
                  onBlur={() => {dragChangedRef.current = false;}}
                />
              </label>
              <label className="comic-range" title="The font scale for this element">
                <span>Size</span>
                <input type="range" min={0.5} max={4} step={0.05} value={selectedText.size} onChange={(event) => applyLive(setTextSize(docRef.current, selectedText.id, parseFloat(event.target.value)))} onPointerUp={() => {dragChangedRef.current = false;}} />
                <span className="comic-range-value">{selectedText.size.toFixed(2)}×</span>
              </label>
              {selectedText.kind === 'balloon' && selectedText.tail ? (
                <p className="hint">Drag the round tail handle on the page to aim at the speaker.</p>
              ) : null}
              {selectedText.kind === 'balloon' && !selectedText.tail ? (
                <button
                  type="button"
                  title="Grow a tail from the balloon's bottom — then drag its round tip at the speaker"
                  onClick={() => commit(setTextTail(docRef.current, selectedText.id, selectedText.x + selectedText.width / 2, Math.min(1, selectedText.y + selectedText.height + 0.12)))}
                >
                  Add tail
                </button>
              ) : null}
              <button type="button" className="comic-danger" onClick={() => {commit(removeText(docRef.current, selectedText.id)); setSelection({kind: 'doc'});}}>Delete lettering</button>
            </>
          ) : selection.kind === 'panel' && selectedPanel ? (
            <>
              <strong>Panel</strong>
              <p className="hint">{selectedPanel.points.length} corners · {selectedPanel.image ? `${selectedPanel.image.ref.width}×${selectedPanel.image.ref.height} art` : 'no art'}</p>
              {selectedPanel.image ? (
                <>
                  <div className="comic-field-row">
                    <label className="comic-field" title="Cover fills the frame and crops around the focus; contain fits the whole image inside">
                      <span>Fit</span>
                      <select value={selectedPanel.image.fit} onChange={(event) => commit(setPanelFit(docRef.current, selectedPanel.id, event.target.value === 'contain' ? 'contain' : 'cover'))}>
                        <option value="cover">Cover (fill &amp; crop)</option>
                        <option value="contain">Contain (fit whole)</option>
                      </select>
                    </label>
                  </div>
                  {selectedPanel.image.fit === 'cover' ? (
                    <>
                      <label className="comic-range" title="Which part of the image a cover crop shows horizontally — or ⌥-drag inside the panel">
                        <span>Crop X</span>
                        <input type="range" min={0} max={1} step={0.01} value={selectedPanel.image.focusX} onChange={(event) => applyLive(setPanelFocus(docRef.current, selectedPanel.id, parseFloat(event.target.value), selectedPanel.image!.focusY))} onPointerUp={() => {dragChangedRef.current = false;}} />
                      </label>
                      <label className="comic-range" title="Which part of the image a cover crop shows vertically">
                        <span>Crop Y</span>
                        <input type="range" min={0} max={1} step={0.01} value={selectedPanel.image.focusY} onChange={(event) => applyLive(setPanelFocus(docRef.current, selectedPanel.id, selectedPanel.image!.focusX, parseFloat(event.target.value)))} onPointerUp={() => {dragChangedRef.current = false;}} />
                      </label>
                      <label className="comic-range" title="Push in on a detail (1 = fill exactly)">
                        <span>Zoom</span>
                        <input type="range" min={1} max={4} step={0.05} value={selectedPanel.image.zoom} onChange={(event) => applyLive(setPanelZoom(docRef.current, selectedPanel.id, parseFloat(event.target.value)))} onPointerUp={() => {dragChangedRef.current = false;}} />
                      </label>
                    </>
                  ) : null}
                  {missingInPanel ? <p className="comic-warning">This panel's image file is missing on disk.</p> : null}
                  <button type="button" className="comic-danger" onClick={() => commit(setPanelImage(docRef.current, selectedPanel.id, null))}>Remove art</button>
                </>
              ) : (
                <p className="hint">Drag art from the tray onto this panel.</p>
              )}
              <div className="comic-field-row">
                <button type="button" title="Paint this panel over its neighbors (z-order)" onClick={() => {if (page) commit(movePanel(docRef.current, page.id, selectedPanel.id, page.panels.length - 1));}}>Bring to front</button>
                <button type="button" title="Sink this panel beneath its neighbors" onClick={() => {if (page) commit(movePanel(docRef.current, page.id, selectedPanel.id, 0));}}>Send to back</button>
              </div>
              <button type="button" className="comic-danger" onClick={deleteSelectedPanel}>Delete panel</button>
            </>
          ) : (
            <>
              <strong>Page</strong>
              <div className="comic-field-row comic-field-with-action">
                <label className="comic-field" title="The page's shape">
                  <span>Aspect</span>
                  <select value={page?.aspect ?? comicDefaultAspect} onChange={(event) => {if (page) commit(setPageAspect(docRef.current, page.id, event.target.value));}} disabled={!page}>
                    {comicAspectPresets.map((preset) => (
                      <option key={preset.name} value={preset.name}>{preset.label}</option>
                    ))}
                    <option value="custom">Custom…</option>
                  </select>
                </label>
                <button
                  type="button"
                  className="comic-field-action"
                  disabled={!page || doc.pages.length < 2 || aspectIsBookWide}
                  title="Apply to all pages"
                  aria-label="Apply to all pages"
                  onClick={() => {
                    if (!page) return;
                    const next = setAllPagesAspect(docRef.current, page.aspect, page.customAspect);
                    if (!sameComicDoc(next, docRef.current)) commit(next);
                  }}
                >
                  <ApplyToAllIcon />
                </button>
              </div>
              {page?.aspect === 'custom' ? (
                <label className="comic-field" title="Width ÷ height, clamped to 0.25–4">
                  <span>Ratio (w÷h)</span>
                  <input
                    type="number"
                    step={0.05}
                    min={0.25}
                    max={4}
                    value={page.customAspect || 0.75}
                    onChange={(event) => {if (page) commit(setPageAspect(docRef.current, page.id, 'custom', parseFloat(event.target.value)));}}
                    disabled={!page}
                  />
                </label>
              ) : null}
              <label className="comic-field" title="Front cover is pinned to page 1; back cover is pinned to the last page">
                <span>Page role</span>
                <select
                  value={page?.role ?? ''}
                  disabled={!page}
                  onChange={(event) => {
                    if (page) commit(setPageRole(docRef.current, page.id, event.target.value as ComicPageRole));
                  }}
                >
                  <option value="">Interior page</option>
                  <option value={comicRoleFrontCover}>Front cover (page 1)</option>
                  <option value={comicRoleBackCover}>Back cover (last page)</option>
                </select>
              </label>
              <label className="comic-field" title="A typed page takes no page number and is named by its type in the EPUB’s table of contents and landmarks; a story page is numbered">
                <span>Page type</span>
                <select
                  value={page?.role ? '__cover__' : comicPageTypeKnown(page?.type ?? '') ? page?.type : ''}
                  disabled={!page || !!page.role}
                  onChange={(event) => {
                    if (page) commit(setPageType(docRef.current, page.id, event.target.value as ComicPageType));
                  }}
                >
                  {page?.role ? <option value="__cover__">— a cover takes no page type</option> : null}
                  {(['story', 'front', 'back'] as const).map((section) => (
                    <optgroup key={section} label={section === 'story' ? 'Story' : section === 'front' ? 'Front matter' : 'Back matter'}>
                      {comicPageTypes.filter((entry) => entry.section === section).map((entry) => (
                        <option key={entry.name || 'story'} value={entry.name}>{entry.label}</option>
                      ))}
                    </optgroup>
                  ))}
                </select>
              </label>
              <label className="comic-field" title="A screen-reader description of the page, embedded in EPUB 3 exports. On a story page the EPUB also appends the dialogue, captions and sound effects as typed — Publish’s options turn that off">
                <span>Alt text (accessibility)</span>
                <textarea
                  rows={2}
                  value={page?.alt ?? ''}
                  disabled={!page}
                  placeholder="Describe what happens on this page…"
                  onChange={(event) => {
                    if (page) applyLive(setPageAlt(docRef.current, page.id, event.target.value));
                  }}
                  onBlur={() => {dragChangedRef.current = false;}}
                />
              </label>
              {coverPreview ? (
                <>
                  <strong>Cover</strong>
                  <div className="comic-cover-check">
                    {coverThumb ? (
                      <img className="comic-cover-thumb" src={coverThumb} alt="The front cover at the size of a bookstore listing" />
                    ) : (
                      <span className="comic-cover-thumb comic-cover-thumb-empty">Rendering…</span>
                    )}
                    <div className="comic-cover-check-body">
                      <p className="hint">Bookstore size — the cover as a store listing shows it. If the title doesn’t read here, select it on the page and raise its Size.</p>
                      {coverPreview.added > 0 ? (
                        <button
                          type="button"
                          title="Lay the series, title, subtitle, credits and publisher from Book Details onto the cover as plain text"
                          onClick={() => commit(coverPreview.doc)}
                        >
                          Add title &amp; credits
                        </button>
                      ) : (
                        <p className="hint">{coverPreview.note}</p>
                      )}
                    </div>
                  </div>
                </>
              ) : null}
              <strong>Book</strong>
              <label className="comic-range" title="The whitespace the grid stamps leave between panels">
                <span>Gutter</span>
                <input type="range" min={0} max={comicGutterMax} step={0.002} value={doc.style.gutter} onChange={(event) => applyLive(setComicStyle(docRef.current, {gutter: parseFloat(event.target.value)}))} onPointerUp={() => {dragChangedRef.current = false;}} />
                <span className="comic-range-value">{Math.round(doc.style.gutter * 1000) / 10}%</span>
              </label>
              <label className="comic-range" title="Every panel's border stroke, as a share of page width">
                <span>Border</span>
                <input type="range" min={0} max={comicBorderMax} step={0.0005} value={doc.style.border} onChange={(event) => applyLive(setComicStyle(docRef.current, {border: parseFloat(event.target.value)}))} onPointerUp={() => {dragChangedRef.current = false;}} />
                <span className="comic-range-value">{Math.round(doc.style.border * 1000) / 10}%</span>
              </label>
              <p className="hint">Select a panel to shape it: drag corners, ⌥-click a corner to remove it, double-click an edge to add one.</p>
            </>
          )}
          <strong>Export</strong>
          <p className="hint">{doc.pages.length} {doc.pages.length === 1 ? 'page' : 'pages'} → Publish builds bookstore EPUB 3, PDF, CBZ, page images, or store cover; quick buttons below file a PDF or adopt this page into chat.</p>
          <div className="comic-field-row">
            <button
              type="button"
              className="editor-generate"
              disabled={exporting || saving || problems.length > 0}
              onClick={() => {setPublishError(''); setPublishOpen(true);}}
            >
              Publish &amp; Export…
            </button>
          </div>
          <div className="comic-field-row">
            <button
              type="button"
              disabled={exporting || saving || problems.length > 0}
              title={dirty || !activeArtifactID
                ? 'Save the working book as a revision, then render that revision to PDF'
                : 'Render the pinned revision to PDF'}
              onClick={() => void exportPDF()}
            >
              {dirty || !activeArtifactID ? 'Save & export PDF' : 'Quick PDF'}
            </button>
            <button type="button" disabled={exporting || saving || !page} title={dirty || !activeArtifactID ? 'Save the working book as a revision, then rasterize this page and attach it to the conversation' : 'Rasterize this page (2× page width) and attach it to the conversation'} onClick={() => void exportPagePNG()}>
              {dirty || !activeArtifactID ? 'Save & export page PNG' : 'Export page PNG'}
            </button>
          </div>
          {loadError ? <div className="editor-error">{loadError}</div> : null}
        </aside>
      </div>
      <EditsPanel count={log.length + exportsLog.length} emptyText="Nothing saved or exported yet." bodyReservePx={editsPanelBodyReservePx}>
        <ul className="editor-op-list">
          {exportsLog.map((entry, index) => (
            <li key={`export-${index}`} className="editor-op editor-op-done">
              <span className="editor-op-thumb-glyph">⤓</span>
              <div className="editor-op-meta">
                <span className="editor-op-title">Exported · {entry.label}</span>
                <span className="editor-op-sub" title={entry.detail}>{entry.at} → {entry.detail}</span>
              </div>
              <div className="editor-op-actions">
                {entry.url ? (
                  <button
                    type="button"
                    title="Save the exported page to disk"
                    onClick={() => {
                      void trackSave('page image', SaveImage(main.SaveImageRequest.createFrom({image: entry.url, suggestedName: entry.fileName})));
                    }}
                  >
                    Download
                  </button>
                ) : null}
                {entry.path ? (
                  <button
                    type="button"
                    title="Save the exported PDF to disk again"
                    onClick={() => {
                      void trackSave('PDF', SaveComicPDF(main.SaveTranscriptRequest.createFrom({path: entry.path, suggestedName: entry.fileName})));
                    }}
                  >
                    Download
                  </button>
                ) : null}
              </div>
            </li>
          ))}
          {log.map((entry, index) => (
            <li key={index} className="editor-op editor-op-done">
              <span className="editor-op-thumb-glyph">✓</span>
              <div className="editor-op-meta">
                <span className="editor-op-title">Saved · {entry.name} · {entry.pages} {entry.pages === 1 ? 'page' : 'pages'} · {entry.artifactId.slice(0, 12)}</span>
                <span className="editor-op-sub" title={entry.url}>{entry.at} → attached to the conversation</span>
              </div>
              <div className="editor-op-actions">
                <button
                  type="button"
                  disabled={loadingRevision || entry.artifactId === activeArtifactID}
                  title={entry.artifactId === activeArtifactID ? 'This revision is already on the stage' : 'Continue editing from this revision'}
                  onClick={() => void loadRevision(entry.artifactId)}
                >
                  Use as source
                </button>
                <button type="button" onClick={() => void downloadSaved(entry.url, index)}>Download</button>
              </div>
            </li>
          ))}
        </ul>
      </EditsPanel>
      {trayDrag ? (
        <div className="comic-tray-ghost" style={{left: trayDrag.client.x, top: trayDrag.client.y}}>
          <img src={artifactImageURL(trayDrag.ref)} alt="" draggable={false} />
        </div>
      ) : null}
      {detailsOpen ? (
        <ComicDetailsDialog
          doc={doc}
          profiles={profiles}
          covered={!!profileEditor || pickerPick}
          onSave={(nextName, nextPub: ComicPublication) => {
            const renamed = renameComic(docRef.current, nextName);
            commit(updatePublication(renamed, nextPub));
            setNameDraft(renamed.name);
          }}
          // A profile fill lands on the book at once, not at Apply: it is its
          // own undoable edit, only of the fields the profile fills in, and
          // the page builders and the cover lettering read Book Details from
          // the book.
          onPatch={(details) => commit(updatePublication(docRef.current, details))}
          onSaveAsProfile={() => openProfileEditor(profileFromBook(doc))}
          onManageProfiles={() => openProfileEditor(null)}
          onClose={() => setDetailsOpen(false)}
        />
      ) : null}
      {insertOpen ? (
        <ComicInsertPageDialog
          doc={doc}
          profiles={profiles}
          covered={!!profileEditor || pickerPick}
          onPickImage={startPick}
          onInsert={(result) => {
            commit(result.doc);
            endPick(null);
            setInsertOpen(false);
            const first = result.pageIDs[0];
            if (first) {
              setActivePageID(first);
              setSelection({kind: 'doc'});
              setDraftPoints([]);
            }
            const inserted = result.doc.pages.filter((candidate) => result.pageIDs.includes(candidate.id));
            const fresh = inserted.filter((candidate) => !doc.pages.some((old) => old.id === candidate.id));
            const label = (candidate: (typeof inserted)[number]) => (candidate.role === comicRoleBackCover ? 'Back cover' : comicPageTypeInfo(candidate.type).label);
            notifySuccess(
              fresh.length === 0 ? 'Back cover updated' : fresh.length === 1 ? `${label(fresh[0])} inserted` : `${fresh.length} publishing pages inserted`,
              {message: inserted.map(label).join(' · ')},
            );
          }}
          onManageProfiles={() => openProfileEditor(null)}
          onClose={() => {
            endPick(null);
            setInsertOpen(false);
          }}
        />
      ) : null}
      {profileEditor ? (
        <ComicProfilesDialog
          profiles={profiles}
          seed={profileEditor.seed}
          onSaved={(profile) => {
            // The saved profile as the binding normalized it replaces its
            // entry, or starts the list.
            setProfiles((current) => (current.some((candidate) => candidate.id === profile.id) ? current.map((candidate) => (candidate.id === profile.id ? profile : candidate)) : [...current, profile]));
          }}
          onDeleted={(id) => setProfiles((current) => current.filter((candidate) => candidate.id !== id))}
          onPickImage={startPick}
          onClose={() => {
            endPick(null);
            setProfileEditor(null);
          }}
        />
      ) : null}
      {pickerPick ? (
        <div className="comic-modal-backdrop comic-modal-top" role="dialog" aria-modal="true" aria-label="Choose an image" onClick={() => endPick(null)}>
          <div className="comic-modal comic-modal-picker" onClick={(event) => event.stopPropagation()}>
            <div className="comic-modal-head">
              <h3>Choose an image</h3>
              <button type="button" className="comic-modal-close" onClick={() => endPick(null)} aria-label="Close">×</button>
            </div>
            <div className="comic-modal-body">
              <input
                type="text"
                value={pickQuery}
                placeholder="Filter by id or conversation…"
                aria-label="Filter images"
                onChange={(event) => setPickQuery(event.target.value)}
              />
              {pickTray.length === 0 && pickAssets.length === 0 ? (
                <p className="hint">
                  {imageAssets.length === 0 && doc.unplaced.length === 0
                    ? 'No images found — attach or generate art in the conversation first, or import image files into the art tray.'
                    : 'No image matches that filter.'}
                </p>
              ) : null}
              {pickTray.length > 0 ? (
                <>
                  <p className="hint">From the art tray:</p>
                  <div className="comic-pick-grid">
                    {pickTray.map((ref) => (
                      <button type="button" key={ref.artifactId} className="comic-pick-item" title={`${ref.artifactId} · art tray`} onClick={() => endPick(ref)}>
                        <img src={artifactImageURL(ref)} alt="" loading="lazy" draggable={false} />
                        <span>{ref.artifactId.slice(0, 14)}</span>
                      </button>
                    ))}
                  </div>
                </>
              ) : null}
              {pickAssets.length > 0 ? (
                <div className="comic-pick-grid">
                  {pickAssets.map((asset) => (
                    <button
                      key={`${asset.id}-${asset.conversationId}`}
                      type="button"
                      className="comic-pick-item"
                      disabled={addingIDs.includes(asset.id)}
                      title={`${asset.id}${asset.conversationTitle ? ` · ${asset.conversationTitle}` : ''}`}
                      onClick={() => void pickImageAsset(asset)}
                    >
                      <img src={asset.url} alt="" loading="lazy" draggable={false} />
                      <span>{addingIDs.includes(asset.id) ? 'measuring…' : asset.id.slice(0, 14)}</span>
                    </button>
                  ))}
                </div>
              ) : null}
              {pickerError ? <div className="editor-error">{pickerError}</div> : null}
            </div>
          </div>
        </div>
      ) : null}
      {publishOpen ? (
        <ComicExportDialog
          doc={doc}
          activeOp={publishOp}
          busy={publishBusy}
          error={publishError}
          onOpenDetails={() => {
            setPublishOpen(false);
            setDetailsOpen(true);
          }}
          onStart={(opts) => void startPublishingExport(opts)}
          onClose={() => setPublishOpen(false)}
        />
      ) : null}
    </section>
  );
}

// Local imports kept beside the component body (the model is pure; this one
// adapter keeps the picker's landing terse).
function normalizeComicRef(wire: any): ComicMediaRef {
  return normalizeComicDoc({pages: [], unplaced: [wire]}).unplaced[0];
}

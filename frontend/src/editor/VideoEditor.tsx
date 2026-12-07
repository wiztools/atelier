import {Fragment, useEffect, useMemo, useRef, useState} from 'react';
import * as AppBindings from '../../wailsjs/go/main/App';
import {main} from '../../wailsjs/go/models';
import {EventsOn} from '../../wailsjs/runtime/runtime';
import {notifyError, notifySuccess, trackSave} from '../notifications';
import {EditsPanel} from './EditsPanel';
import {EditKebabMenu} from './EditKebabMenu';
import {EditorHeader} from './EditorHeader';
import {VideoStage} from './VideoStage';
import {VideoSpeedStage} from './VideoSpeedStage';
import {VideoSpeedTimeline} from './VideoSpeedTimeline';
import {VideoTimeline} from './VideoTimeline';
import {formatTime as formatClock} from './VideoTimelineControls';
import {VideoTrimStage} from './VideoTrimStage';
import {VideoTrimTimeline} from './VideoTrimTimeline';
import {mergeVideoEditOperations as mergeOperations, terminalVideoEditStatus as terminalStatus} from './videoEditState';
import {
  VideoReframeAspectRatio,
  VideoReframeInterpolation,
  VideoReframeParams,
  VideoReframeRect,
  evaluateVideoReframe,
  validateVideoReframe,
} from './videoReframe';
import {
  VideoSpeedDraft,
  VideoSpeedParams,
  addSpeedRange,
  defaultVideoSpeedDraft,
  formatVideoSpeed,
  formatVideoSpeedNumber,
  maxVideoSpeedRanges,
  moveSpeedRange,
  nearestRangeEdgeIndex,
  nudgeSpeedRange,
  rangeRenderedSeconds,
  removeSpeedRange,
  sameSpeedDraft,
  setSpeedRangeEdge,
  setSpeedRangeSpeed,
  setWholeClipSpeed,
  validateVideoSpeedParams,
  videoSpeedOutputSeconds,
  videoSpeedPresets,
  videoSpeedSummary,
} from './videoSpeedModel';
import {
  VideoOutputPreset,
  changeVideoAspectWithOutput,
  defaultVideoReframeParams,
  deleteVideoReframeMarker,
  markerIndexAtTime,
  moveVideoReframeMarkerTime,
  outputForVideoPreset,
  sameVideoParams,
  selectedVideoRect,
  setVideoOutputPreset,
  updateVideoReframeMarker,
  upsertVideoReframeMarker,
  videoReframeAspects,
} from './videoTimelineModel';
import {
  VideoTrimDraft,
  VideoTrimParams,
  addCut,
  defaultVideoTrimDraft,
  deleteCut,
  draftFromSegments,
  keptSeconds,
  moveCut,
  regionIndexAt,
  sameTrimDraft,
  segmentsFromDraft,
  skipRangesForPlayback,
  toggleRegionRemoved,
  trimRegionBounds,
  validateVideoTrimParams,
} from './videoTrimModel';
import {DetachedDraft, detachedDraftLifecycle} from './detachedDraft';
import './videoEditor.css';

type VideoEditSourceInfo = main.EditSourceInfo;

export type VideoEditorHandle = {
  source: VideoEditSourceInfo;
  sessionID?: string;
  draft?: DetachedDraft;
};

// The editor's tools — one tab, one kind of edit, one undo stack each.
type VideoTool = 'trim' | 'speed' | 'reframe';

type VideoEditOperation = Omit<main.EditOperation, 'convertValues' | 'reframe' | 'trim' | 'speed'> & {
  reframe?: main.VideoReframeParams | VideoReframeParams;
  trim?: main.VideoTrimParams | VideoTrimParams;
  speed?: main.VideoSpeedParams | VideoSpeedParams;
};

type VideoEditSessionState = Omit<main.EditSessionState, 'source' | 'operations' | 'convertValues'> & {
  source: VideoEditSourceInfo;
  operations: VideoEditOperation[];
};

type EditOperationEventView = {
  sessionConversationId: string;
  operation: VideoEditOperation;
};

type VideoEditSubmitRequest = {
  parentConversationId: string;
  sourceArtifactId: string;
  sessionConversationId: string;
  inputArtifactId: string;
  sourceDigest?: string;
  libraryId?: string;
  lifecycle?: main.EditorSaveLifecycle;
  reframe?: VideoReframeParams;
  trim?: VideoTrimParams;
  speed?: VideoSpeedParams;
};

const editEventOp = 'atelier:edit-op';
function formatEditorError(error: unknown): string {
  if (typeof error === 'string') return error;
  if (error instanceof Error) return error.message;
  try {
    return JSON.stringify(error);
  } catch {
    return String(error);
  }
}

function formatTime(value: number): string {
  const seconds = Math.max(0, Number.isFinite(value) ? value : 0);
  const whole = Math.floor(seconds);
  const minutes = Math.floor(whole / 60);
  const rest = whole % 60;
  return `${minutes}:${String(rest).padStart(2, '0')}`;
}

function operationTitle(op: VideoEditOperation): string {
  if (op.kind === 'video-reframe' && op.reframe) {
    return `Reframe · ${op.reframe.aspectRatio} · ${op.reframe.output.width} x ${op.reframe.output.height}`;
  }
  if (op.kind === 'video-trim' && op.trim) {
    try {
      const segments = validateVideoTrimParams(op.trim).segments;
      const kept = segments.reduce((total, segment) => total + segment.endSeconds - segment.startSeconds, 0);
      return `Trim · ${kept.toFixed(1)}s · ${segments.length} ${segments.length === 1 ? 'segment' : 'segments'}`;
    } catch {
      return 'Trim';
    }
  }
  if (op.kind === 'video-speed' && op.speed) {
    try {
      const {ranges, source} = validateVideoSpeedParams(op.speed);
      return `Speed · ${videoSpeedSummary(ranges, source.durationSeconds)} · renders ${videoSpeedOutputSeconds(ranges, source.durationSeconds).toFixed(1)}s`;
    } catch {
      return 'Speed';
    }
  }
  return op.kind || 'Video edit';
}

// toolOfOperation names the tool that made an operation, by its payload.
function toolOfOperation(op: VideoEditOperation): VideoTool | '' {
  if (op.trim) return 'trim';
  if (op.speed) return 'speed';
  if (op.reframe) return 'reframe';
  return '';
}

// operationNouns words an operation's edit and its result for the stage note.
function operationNouns(tool: VideoTool | ''): {kind: string; result: string} {
  switch (tool) {
    case 'trim':
      return {kind: 'trim', result: 'trimmed'};
    case 'speed':
      return {kind: 'speed change', result: 'retimed'};
    default:
      return {kind: 'reframe', result: 'reframed'};
  }
}

function statusLabel(status: string): string {
  switch (status) {
    case 'queued':
      return 'queued';
    case 'running':
      return 'rendering';
    case 'failed':
      return 'failed';
    case 'cancelled':
      return 'cancelled';
    default:
      return 'done';
  }
}

function posterURL(url: string): string {
  return url.replace(/\.[^/.?#]+(?:[?#].*)?$/, '_poster.jpg');
}

function sourceForParams(source: VideoEditSourceInfo): {width: number; height: number; durationSeconds: number} {
  return {
    width: Math.max(2, source.width ?? 2),
    height: Math.max(2, source.height ?? 2),
    durationSeconds: source.durationSeconds && source.durationSeconds > 0 ? source.durationSeconds : 0.1,
  };
}

function releaseVideoPreview(url: string): void {
  void AppBindings.ReleaseVideoEditSourcePreview(url).catch(() => {});
}

// CommitField commits on blur or Enter, so typing never fights the model's
// clamps mid-edit — "1" on the way to "1.5" must not remove a speed range,
// since 1x is no retime. It shows the committed value until the user edits;
// an unparseable entry restores it.
function CommitField(props: {id: string; value: string; disabled: boolean; title?: string; onCommit: (text: string) => void}) {
  const [text, setText] = useState(props.value);
  const [editing, setEditing] = useState(false);
  useEffect(() => {
    if (!editing) setText(props.value);
  }, [props.value, editing]);
  const commit = () => {
    setEditing(false);
    if (text.trim() !== props.value) props.onCommit(text.trim());
    // The committed value wins: clamped, or restored when unparseable.
    setText(props.value);
  };
  return (
    <input
      id={props.id}
      type="text"
      inputMode="decimal"
      value={text}
      disabled={props.disabled}
      title={props.title}
      onChange={(event) => setText(event.target.value)}
      onFocus={() => setEditing(true)}
      onBlur={commit}
      onKeyDown={(event) => {
        if (event.key === 'Enter') {
          event.preventDefault();
          event.currentTarget.blur();
        }
      }}
    />
  );
}

// StageSourceNote states which clip the tool on screen will act on: the one
// on stage, which stays the input until a result is adopted with "Use as
// source". A finished result from ANOTHER tool that sits unadopted is the
// trap — a trim just rendered, and a Speed render would quietly act on the
// untrimmed clip — so the note names it and offers the adoption in place.
// The trim tool iterates on its own draft over the same input, so only the
// Speed tool carries the plain note when there is nothing to adopt.
function StageSourceNote(props: {
  tool: VideoTool;
  duration: number;
  newestResult?: VideoEditOperation;
  stageShowsNewestResult: boolean;
  busy: boolean;
  onAdopt: (op: VideoEditOperation) => void;
}) {
  const newest = props.newestResult;
  const adopt = newest && !props.stageShowsNewestResult && toolOfOperation(newest) !== props.tool ? newest : undefined;
  if (!adopt && props.tool !== 'speed') return null;
  return (
    <div className={`video-source-note${adopt ? ' adopt' : ''}`}>
      <span>
        {props.tool === 'speed' ? 'Speed' : 'Reframe'} applies to the clip on stage · {formatTime(props.duration)}
        {props.stageShowsNewestResult && newest ? ` · the ${operationNouns(toolOfOperation(newest)).result} result` : ''}
        {adopt ? `. A newer ${operationNouns(toolOfOperation(adopt)).kind} result (${formatTime(adopt.resultDurationSeconds || props.duration)}) is not on stage yet — this render would skip it.` : ''}
      </span>
      {adopt ? (
        <button type="button" disabled={props.busy} onClick={() => props.onAdopt(adopt)}>
          Use the {operationNouns(toolOfOperation(adopt)).result} result as the source
        </button>
      ) : null}
    </div>
  );
}

// The Edits panel's height clamp needs this editor's content floor: header +
// stage minimum (260px) + the timeline row + paddings, plus slack to match
// the image editor's proportions. The panel never grows past it.
const editsPanelBodyReservePx = 640;

export function VideoEditor(props: {
  handle: VideoEditorHandle;
  // True while the editor is hidden beneath another screen (Settings). Pauses
  // preview playback and detaches the global shortcuts; all edit state stays.
  suspended?: boolean;
  onClose: () => void;
  onOpenParent: (conversationID: string) => void;
  onSessionCreated: (sessionID: string) => void;
  onConversationCreated?: (conversationID: string) => void;
  onResultAdded?: (conversationID: string) => void;
  onDirtyChange?: (dirty: boolean) => void;
  onOpenSettings?: () => void;
}) {
  const [parentID, setParentID] = useState(props.handle.source.conversationId);
  const parentIDRef = useRef(props.handle.source.conversationId);
  const [sourceArtifactID] = useState(props.handle.source.artifactId);
  const [sessionID, setSessionID] = useState(props.handle.sessionID ?? '');
  const [session, setSession] = useState<VideoEditSessionState | null>(null);
  const [source, setSource] = useState<VideoEditSourceInfo>(props.handle.source);
  const [params, setParams] = useState<VideoReframeParams>(() => defaultVideoReframeParams(sourceForParams(props.handle.source)));
  const [baseline, setBaseline] = useState<VideoReframeParams>(() => defaultVideoReframeParams(sourceForParams(props.handle.source)));
  const [outputPreset, setOutputPreset] = useState<VideoOutputPreset>('source');
  const [selectedMarkerIndex, setSelectedMarkerIndex] = useState(0);
  const [currentTime, setCurrentTime] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [previewMuted, setPreviewMuted] = useState(false);
  const [undoStack, setUndoStack] = useState<VideoReframeParams[]>([]);
  const [redoStack, setRedoStack] = useState<VideoReframeParams[]>([]);
  // The trim/cut tool's parallel draft. Both tools keep their state when the
  // other is active, exactly like the image editor's crop/inpaint pair.
  const [tool, setTool] = useState<VideoTool>('trim');
  const [trimDraft, setTrimDraft] = useState<VideoTrimDraft>(() => defaultVideoTrimDraft());
  const [trimBaseline, setTrimBaseline] = useState<VideoTrimDraft>(() => defaultVideoTrimDraft());
  const [selectedCutIndex, setSelectedCutIndex] = useState(-1);
  const [trimUndoStack, setTrimUndoStack] = useState<VideoTrimDraft[]>([]);
  const [trimRedoStack, setTrimRedoStack] = useState<VideoTrimDraft[]>([]);
  // The Speed tool keeps the same set. Its draft is the retime ranges
  // themselves (videoSpeedModel), and the selection says whether the speed
  // control edits one range or the whole clip (-1).
  const [speedDraft, setSpeedDraft] = useState<VideoSpeedDraft>(() => defaultVideoSpeedDraft());
  const [speedBaseline, setSpeedBaseline] = useState<VideoSpeedDraft>(() => defaultVideoSpeedDraft());
  const [selectedSpeedIndex, setSelectedSpeedIndex] = useState(-1);
  const [speedUndoStack, setSpeedUndoStack] = useState<VideoSpeedDraft[]>([]);
  const [speedRedoStack, setSpeedRedoStack] = useState<VideoSpeedDraft[]>([]);
  // loadError is the session load's alone — it disables Render, so an action
  // failure (submit, "Use as source", a restore) toasts instead of landing here.
  const [loadError, setLoadError] = useState('');
  const [adoptingID, setAdoptingID] = useState('');
  const [deletingID, setDeletingID] = useState('');
  const [compareOpID, setCompareOpID] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [loading, setLoading] = useState(Boolean(props.handle.sessionID));
  const eventOperations = useRef(new Map<string, VideoEditOperation>());
  const submitLock = useRef(false);
  const hydratedSession = useRef('');
  const markerMoveBaseline = useRef<VideoReframeParams | null>(null);
  const cutMoveBaseline = useRef<VideoTrimDraft | null>(null);
  // Speed drags read and write the draft through a ref: pointer moves can
  // arrive faster than React re-renders, and each must build on the last.
  const speedDraftRef = useRef(speedDraft);
  speedDraftRef.current = speedDraft;
  const speedDragBaseline = useRef<VideoSpeedDraft | null>(null);
  const speedDrag = useRef<{kind: 'in' | 'out' | 'move'; index: number} | null>(null);
  const previewResources = useRef(new Set<string>([props.handle.source.url, ...(props.handle.source.thumbnails || [])]));
  const pendingReleases = useRef(new Map<string, number>());

  const ops = session?.operations ?? [];
  const runningOpID = session?.runningOperationId ?? '';
  const busy = loading || submitting || runningOpID !== '';
  const outputNotice = outputForVideoPreset(params, outputPreset).notices;
  const duration = params.source.durationSeconds;
  // The Speed tool reads its clip off the stage rather than the reframe
  // params: a restored or re-opened op can put a different clip there.
  const speedSource = sourceForParams(source);
  const dirty = useMemo(
    () => (tool === 'trim' ? !sameTrimDraft(trimDraft, trimBaseline) : tool === 'speed' ? !sameSpeedDraft(speedDraft, speedBaseline) : !sameVideoParams(params, baseline)),
    [tool, params, baseline, trimDraft, trimBaseline, speedDraft, speedBaseline],
  );
  const orderedOps = useMemo(() => [...ops].reverse(), [ops]);
  const runningOp = runningOpID ? ops.find((op) => op.id === runningOpID) : undefined;
  const selectedRect = selectedVideoRect(params, currentTime, selectedMarkerIndex);
  // Trim-tool derived views. trimSegments is the submission payload; trimNoOp
  // disables the render button while nothing is actually marked for removal.
  const trimSegments = useMemo(() => segmentsFromDraft(trimDraft, duration), [trimDraft, duration]);
  const trimRegions = useMemo(() => trimRegionBounds(trimDraft, duration), [trimDraft, duration]);
  const playheadRegion = regionIndexAt(trimDraft, duration, currentTime);
  const trimKept = useMemo(() => keptSeconds(trimDraft, duration), [trimDraft, duration]);
  const trimNoOp = trimSegments.length === 1 && trimSegments[0].startSeconds <= 0.001 && trimSegments[0].endSeconds >= duration - 0.001;
  // Speed-tool derived views: the render's length, and the range the speed
  // control edits (none selected: the whole clip).
  const speedNoOp = speedDraft.length === 0;
  const speedOutput = videoSpeedOutputSeconds(speedDraft, speedSource.durationSeconds);
  const selectedSpeedRange = selectedSpeedIndex >= 0 && selectedSpeedIndex < speedDraft.length ? speedDraft[selectedSpeedIndex] : undefined;
  // With nothing selected the control reads the whole clip: its one range
  // when the clip is retimed whole, else the normal-speed base.
  const speedTarget = selectedSpeedRange?.speed ?? (speedDraft.length === 1 && speedDraft[0].startSeconds <= 0 && speedDraft[0].endSeconds >= speedSource.durationSeconds ? speedDraft[0].speed : 1);
  // The newest finished result, and whether the stage shows it: every tool
  // renders the clip on stage, which stays the input until "Use as source".
  const newestResult = useMemo(() => [...ops].reverse().find((op) => op.status === 'completed' && op.resultUrl && op.resultArtifactId), [ops]);
  const stageShowsNewestResult = newestResult !== undefined && newestResult.resultArtifactId === source.artifactId;

  useEffect(() => {
    props.onDirtyChange?.(dirty);
  }, [dirty, props.onDirtyChange]);

  useEffect(() => {
    if (props.suspended) setPlaying(false);
  }, [props.suspended]);

  useEffect(() => {
    window.scrollTo(0, 0);
  }, []);

  useEffect(() => {
    previewResources.current.add(source.url);
    for (const thumbnail of source.thumbnails || []) previewResources.current.add(thumbnail);
  }, [source]);
  useEffect(() => {
    // Defer the cleanup release so StrictMode's setup/cleanup replay cannot
    // delete preview files the remounted editor still displays.
    pendingReleases.current.forEach((timer) => clearTimeout(timer));
    pendingReleases.current.clear();
    return () => {
      for (const url of previewResources.current) {
        if (pendingReleases.current.has(url)) continue;
        pendingReleases.current.set(url, window.setTimeout(() => {
          pendingReleases.current.delete(url);
          releaseVideoPreview(url);
        }, 0));
      }
    };
  }, []);

  useEffect(() => {
    if (!sessionID) return;
    let cancelled = false;
    setLoading(true);
    AppBindings.ListEditSession(sessionID)
      .then(async (state) => {
        if (cancelled) return;
        const merged = mergeOperations(state.operations || [], Array.from(eventOperations.current.values()).filter((op) => (state.operations || []).some((item) => item.id === op.id)));
        // The newest recorded operation that carries a payload names the tool
        // the session was last edited with; its params restore as the
        // baseline.
        const restored = merged.filter((op) => op.reframe || op.trim || op.speed).pop();
        const nextSource = await AppBindings.ResolveVideoEditInput(sessionID, restored?.inputArtifactId || state.source.artifactId) as VideoEditSourceInfo;
        if (cancelled) {
          for (const thumbnail of nextSource.thumbnails || []) releaseVideoPreview(thumbnail);
          return;
        }
        // Thumbnail/source preparation can outlast the render. Reconcile
        // again after that await so a terminal event cannot be overwritten
        // by the older snapshot captured before source preparation began.
        setSession((current) => {
          const updates = [
            ...(current?.conversationId === state.conversationId ? current.operations : []),
            ...Array.from(eventOperations.current.values()).filter((op) => state.operations.some((item) => item.id === op.id)),
          ];
          const operations = mergeOperations(state.operations, updates);
          return {...state, operations, runningOperationId: operations.find((op) => !terminalStatus(op.status))?.id || ''};
        });
        setSource(nextSource);
        if (hydratedSession.current !== sessionID) {
          if (restored?.speed) {
            const draft = validateVideoSpeedParams(restored.speed).ranges;
            setTool('speed');
            setSpeedDraft(draft);
            setSpeedBaseline(draft);
            setSelectedSpeedIndex(-1);
            setSpeedUndoStack([]);
            setSpeedRedoStack([]);
          } else if (restored?.trim) {
            const draft = draftFromSegments(validateVideoTrimParams(restored.trim).segments, sourceForParams(nextSource).durationSeconds);
            setTool('trim');
            setTrimDraft(draft);
            setTrimBaseline(draft);
            setSelectedCutIndex(-1);
            setTrimUndoStack([]);
            setTrimRedoStack([]);
          } else {
            const next = restored?.reframe ? validateVideoReframe(restored.reframe) : defaultVideoReframeParams(sourceForParams(nextSource));
            setTool('reframe');
            setParams(next);
            setBaseline(next);
            setSelectedMarkerIndex(0);
          }
          hydratedSession.current = sessionID;
        }
      })
      .catch((error) => {
        if (!cancelled) setLoadError(formatEditorError(error));
      }).finally(() => {if (!cancelled) setLoading(false);});
    return () => {
      cancelled = true;
    };
  }, [sessionID]);

  useEffect(() => {
    const onUpdate = (event: EditOperationEventView) => {
      if (!event?.operation) return;
      const previous = eventOperations.current.get(event.operation.id);
      if (!previous || !terminalStatus(previous.status) || terminalStatus(event.operation.status)) {
        eventOperations.current.set(event.operation.id, event.operation);
      }
      setSession((current) => {
        if (!current || current.conversationId !== event.sessionConversationId) return current;
        const operations = mergeOperations(current.operations, [event.operation]);
        return {...current, operations, runningOperationId: operations.find((op) => !terminalStatus(op.status))?.id || ''};
      });
    };
    // The canceller, not EventsOff(name): that drops every listener for the
    // event, including App's own.
    return EventsOn(editEventOp, onUpdate);
  }, []);

  function commit(next: VideoReframeParams, selectIndex = selectedMarkerIndex) {
    const valid = validateVideoReframe(next);
    setUndoStack((list) => [...list.slice(-99), params]);
    setRedoStack([]);
    setParams(valid);
    setSelectedMarkerIndex(Math.max(0, Math.min(selectIndex, valid.markers.length - 1)));
  }

  function undo() {
    const previous = undoStack[undoStack.length - 1];
    if (!previous) return;
    setRedoStack((list) => [...list, params]);
    setUndoStack((list) => list.slice(0, -1));
    setParams(previous);
    setSelectedMarkerIndex((index) => Math.min(index, previous.markers.length - 1));
  }

  function redo() {
    const next = redoStack[redoStack.length - 1];
    if (!next) return;
    setUndoStack((list) => [...list, params]);
    setRedoStack((list) => list.slice(0, -1));
    setParams(next);
    setSelectedMarkerIndex((index) => Math.min(index, next.markers.length - 1));
  }

  function resetDraft() {
    commit(defaultVideoReframeParams(sourceForParams(source), params.aspectRatio), 0);
  }

  function changeAspect(aspectRatio: VideoReframeAspectRatio) {
    commit(changeVideoAspectWithOutput(params, aspectRatio, outputPreset), selectedMarkerIndex);
  }

  function changeOutput(preset: VideoOutputPreset) {
    setOutputPreset(preset);
    commit(setVideoOutputPreset(params, preset), selectedMarkerIndex);
  }

  function commitFraming(timeSeconds: number, rect: VideoReframeRect) {
    const next = upsertVideoReframeMarker(params, timeSeconds, rect);
    commit(next, markerIndexAtTime(next, timeSeconds));
  }

  function nudgeSelected(dx: number, dy: number) {
    const marker = params.markers[selectedMarkerIndex];
    if (!marker) return;
    commit(updateVideoReframeMarker(params, selectedMarkerIndex, {x: marker.x + dx, y: marker.y + dy}), selectedMarkerIndex);
  }

  function setSelectedXY(axis: 'x' | 'y', value: number) {
    commit(updateVideoReframeMarker(params, selectedMarkerIndex, {[axis]: value}), selectedMarkerIndex);
  }

  function moveMarker(index: number, timeSeconds: number) {
    if (!markerMoveBaseline.current) markerMoveBaseline.current = params;
    const next = moveVideoReframeMarkerTime(params, index, timeSeconds);
    setParams(next);
    setSelectedMarkerIndex(Math.min(index, next.markers.length - 1));
  }

  function finishMoveMarker(index: number, timeSeconds: number) {
    const before = markerMoveBaseline.current || params;
    markerMoveBaseline.current = null;
    const next = moveVideoReframeMarkerTime(params, index, timeSeconds);
    if (sameVideoParams(before, next)) return;
    setUndoStack((list) => [...list.slice(-99), before]);
    setRedoStack([]);
    setParams(next);
  }

  function cancelMoveMarker() {
    if (markerMoveBaseline.current) setParams(markerMoveBaseline.current);
    markerMoveBaseline.current = null;
  }

  function setInterpolation(index: number, interpolationToNext: VideoReframeInterpolation) {
    commit(updateVideoReframeMarker(params, index, {interpolationToNext}), index);
  }

  function deleteMarker(index: number) {
    const next = deleteVideoReframeMarker(params, index);
    commit(next, Math.max(0, Math.min(index - 1, next.markers.length - 1)));
  }

  // Trim-tool draft edits — the reframe marker idiom applied to cut markers.
  function commitTrim(next: VideoTrimDraft) {
    setTrimUndoStack((list) => [...list.slice(-99), trimDraft]);
    setTrimRedoStack([]);
    setTrimDraft(next);
  }

  function undoTrim() {
    const previous = trimUndoStack[trimUndoStack.length - 1];
    if (!previous) return;
    setTrimRedoStack((list) => [...list, trimDraft]);
    setTrimUndoStack((list) => list.slice(0, -1));
    setTrimDraft(previous);
    setSelectedCutIndex(-1);
  }

  function redoTrim() {
    const next = trimRedoStack[trimRedoStack.length - 1];
    if (!next) return;
    setTrimUndoStack((list) => [...list, trimDraft]);
    setTrimRedoStack((list) => list.slice(0, -1));
    setTrimDraft(next);
    setSelectedCutIndex(-1);
  }

  function resetTrimDraft() {
    commitTrim(defaultVideoTrimDraft());
    setSelectedCutIndex(-1);
  }

  function addCutAtPlayhead() {
    let next: VideoTrimDraft;
    try {
      next = addCut(trimDraft, duration, currentTime);
    } catch {
      return;
    }
    commitTrim(next);
    let nearest = -1;
    let distance = Number.POSITIVE_INFINITY;
    next.cuts.forEach((cut, index) => {
      const gap = Math.abs(cut.timeSeconds - currentTime);
      if (gap < distance) {
        nearest = index;
        distance = gap;
      }
    });
    setSelectedCutIndex(nearest);
  }

  function deleteSelectedCut() {
    if (selectedCutIndex < 0 || selectedCutIndex >= trimDraft.cuts.length) return;
    const next = deleteCut(trimDraft, selectedCutIndex);
    commitTrim(next);
    setSelectedCutIndex(Math.min(selectedCutIndex, next.cuts.length - 1));
  }

  function togglePlayheadRegion() {
    commitTrim(toggleRegionRemoved(trimDraft, playheadRegion));
  }

  function nudgeSelectedCut(frames: number) {
    if (frames === 0 || selectedCutIndex < 0 || selectedCutIndex >= trimDraft.cuts.length) return;
    const cut = trimDraft.cuts[selectedCutIndex];
    commitTrim(moveCut(trimDraft, selectedCutIndex, cut.timeSeconds + frames / 30));
  }

  function moveCutAt(index: number, timeSeconds: number) {
    if (!cutMoveBaseline.current) cutMoveBaseline.current = trimDraft;
    const next = moveCut(trimDraft, index, timeSeconds);
    setTrimDraft(next);
    setSelectedCutIndex(Math.min(index, next.cuts.length - 1));
  }

  function finishCutMove(index: number, timeSeconds: number) {
    const before = cutMoveBaseline.current || trimDraft;
    cutMoveBaseline.current = null;
    const next = moveCut(trimDraft, index, timeSeconds);
    if (sameTrimDraft(before, next)) return;
    setTrimUndoStack((list) => [...list.slice(-99), before]);
    setTrimRedoStack([]);
    setTrimDraft(next);
  }

  function cancelCutMove() {
    if (cutMoveBaseline.current) setTrimDraft(cutMoveBaseline.current);
    cutMoveBaseline.current = null;
  }

  // Speed-tool draft edits. A discrete change commits straight onto the undo
  // stack; a timeline drag runs live and commits once on release (the cut
  // markers' idiom).
  function commitSpeed(next: VideoSpeedDraft, selectIndex = selectedSpeedIndex) {
    if (sameSpeedDraft(speedDraftRef.current, next)) {
      setSelectedSpeedIndex(selectIndex);
      return;
    }
    setSpeedUndoStack((list) => [...list.slice(-99), speedDraftRef.current]);
    setSpeedRedoStack([]);
    setSpeedDraft(next);
    setSelectedSpeedIndex(selectIndex);
  }

  function undoSpeed() {
    const previous = speedUndoStack[speedUndoStack.length - 1];
    if (!previous) return;
    setSpeedRedoStack((list) => [...list, speedDraft]);
    setSpeedUndoStack((list) => list.slice(0, -1));
    setSpeedDraft(previous);
    setSelectedSpeedIndex(-1);
  }

  function redoSpeed() {
    const next = speedRedoStack[speedRedoStack.length - 1];
    if (!next) return;
    setSpeedUndoStack((list) => [...list, speedDraft]);
    setSpeedRedoStack((list) => list.slice(0, -1));
    setSpeedDraft(next);
    setSelectedSpeedIndex(-1);
  }

  function resetSpeedDraft() {
    commitSpeed(defaultVideoSpeedDraft(), -1);
  }

  // applySpeed is the preset row and the speed field: it edits the selected
  // range or, with nothing selected, retimes the whole clip with one range
  // (1x clears it).
  function applySpeed(speed: number) {
    const current = speedDraftRef.current;
    const index = selectedSpeedIndex;
    if (index >= 0 && index < current.length) {
      const next = setSpeedRangeSpeed(current, index, speed);
      // A range set to 1x — or fused into an equal-speed neighbour — is
      // gone; otherwise it stays selected.
      commitSpeed(next, next.length === current.length ? index : -1);
      return;
    }
    commitSpeed(setWholeClipSpeed(current, speedSource.durationSeconds, speed), -1);
  }

  function addSpeedRangeAtPlayhead() {
    const added = addSpeedRange(speedDraftRef.current, speedSource.durationSeconds, currentTime);
    if (added) commitSpeed(added.draft, added.index);
  }

  function removeSelectedSpeedRange() {
    if (selectedSpeedIndex < 0 || selectedSpeedIndex >= speedDraftRef.current.length) return;
    commitSpeed(removeSpeedRange(speedDraftRef.current, selectedSpeedIndex), -1);
  }

  // setSpeedRangeBound is the Start/End fields: a typed edge, clamped the way
  // a dragged one is.
  function setSpeedRangeBound(edge: 'in' | 'out', text: string) {
    const index = selectedSpeedIndex;
    const seconds = Number.parseFloat(text);
    if (index < 0 || index >= speedDraftRef.current.length || !Number.isFinite(seconds)) return;
    const next = setSpeedRangeEdge(speedDraftRef.current, speedSource.durationSeconds, index, edge, seconds);
    commitSpeed(next, nearestRangeEdgeIndex(next, edge, seconds));
  }

  function nudgeSelectedSpeedRange(seconds: number) {
    const current = speedDraftRef.current;
    const index = selectedSpeedIndex;
    if (seconds === 0 || index < 0 || index >= current.length) return;
    const next = nudgeSpeedRange(current, speedSource.durationSeconds, index, seconds);
    commitSpeed(next, nearestRangeEdgeIndex(next, 'in', current[index].startSeconds + seconds));
  }

  function beginSpeedDrag(index: number, kind: 'in' | 'out' | 'move') {
    if (!speedDragBaseline.current) speedDragBaseline.current = speedDraftRef.current;
    speedDrag.current = {kind, index};
  }

  function dragSpeedTo(targetSeconds: number) {
    const drag = speedDrag.current;
    if (!drag || drag.index < 0 || drag.index >= speedDraftRef.current.length) return;
    const next = drag.kind === 'move'
      ? moveSpeedRange(speedDraftRef.current, speedSource.durationSeconds, drag.index, targetSeconds)
      : setSpeedRangeEdge(speedDraftRef.current, speedSource.durationSeconds, drag.index, drag.kind, targetSeconds);
    // A merge can shift the indexes: keep hold of the dragged range.
    drag.index = nearestRangeEdgeIndex(next, drag.kind === 'out' ? 'out' : 'in', targetSeconds);
    speedDraftRef.current = next;
    setSpeedDraft(next);
    setSelectedSpeedIndex(drag.index);
  }

  function finishSpeedDrag(cancelled: boolean) {
    const before = speedDragBaseline.current;
    speedDragBaseline.current = null;
    speedDrag.current = null;
    if (!before) return;
    if (cancelled) {
      speedDraftRef.current = before;
      setSpeedDraft(before);
      return;
    }
    if (sameSpeedDraft(before, speedDraftRef.current)) return;
    setSpeedUndoStack((list) => [...list.slice(-99), before]);
    setSpeedRedoStack([]);
  }

  async function submit() {
    if (submitLock.current || busy) return;
    submitLock.current = true;
    setSubmitting(true);
    try {
      const submittedTrim = tool === 'trim'
        ? validateVideoTrimParams({version: 1, source: sourceForParams(source), segments: segmentsFromDraft(trimDraft, duration)})
        : undefined;
      const submittedSpeed = tool === 'speed' ? validateVideoSpeedParams({version: 1, source: speedSource, ranges: speedDraft}) : undefined;
      const submittedReframe = tool === 'trim' || tool === 'speed' ? undefined : validateVideoReframe(params);
      const hostID = parentIDRef.current;
      const request: VideoEditSubmitRequest = {
        parentConversationId: hostID,
        sourceArtifactId: sourceArtifactID,
        sessionConversationId: sessionID,
        inputArtifactId: sessionID ? source.artifactId : '',
        sourceDigest: sessionID ? '' : source.sourceDigest,
        ...(!hostID && props.handle.draft ? {
          libraryId: props.handle.draft.libraryID || undefined,
          lifecycle: detachedDraftLifecycle(props.handle.draft),
        } : {}),
        reframe: submittedReframe,
        trim: submittedTrim,
        speed: submittedSpeed,
      };
      const state = await AppBindings.SubmitVideoEdit(main.VideoEditSubmitRequest.createFrom(request));
      const effectiveParentID = state.parentConversationId || hostID;
      if (!hostID && state.createdParent && effectiveParentID) {
        parentIDRef.current = effectiveParentID;
        setParentID(effectiveParentID);
        props.onConversationCreated?.(effectiveParentID);
      }
      const operation = eventOperations.current.get(state.operation.id) || state.operation;
      setSession((current) => {
        const operations = mergeOperations(current?.operations || [], [state.operation, operation]);
        return {
          source,
          parentConversationId: effectiveParentID,
          parentTitle: state.parentTitle || current?.parentTitle,
          parentAvailable: Boolean(effectiveParentID),
          parentStreaming: false,
          falConfigured: false,
          replicateConfigured: false,
          runwareConfigured: false,
          ...current,
          ...(effectiveParentID ? {parentConversationId: effectiveParentID} : {}),
          ...(state.parentTitle ? {parentTitle: state.parentTitle} : {}),
          conversationId: state.sessionConversationId,
          operations,
          runningOperationId: operations.find((op) => !terminalStatus(op.status))?.id || '',
        };
      });
      if (submittedTrim) setTrimBaseline(trimDraft);
      if (submittedSpeed) setSpeedBaseline(speedDraft);
      if (submittedReframe) setBaseline(submittedReframe);
      if (state.createdSession) {
        hydratedSession.current = state.sessionConversationId;
        setSessionID(state.sessionConversationId);
        props.onSessionCreated(state.sessionConversationId);
      }
      if (state.sourceUrl && state.sourceUrl !== source.url) {
        setSource((current) => ({...current, artifactId: state.operation.inputArtifactId || current.artifactId, url: state.sourceUrl || current.url}));
      }
    } catch (error) {
      notifyError(tool === 'trim' ? "Couldn't start the trim" : tool === 'speed' ? "Couldn't change the speed" : "Couldn't start the reframe", error);
    } finally {
      submitLock.current = false;
      setSubmitting(false);
    }
  }

  async function cancelRunning() {
    if (!sessionID || !runningOpID) return;
    try {
      await AppBindings.CancelVideoEdit(sessionID, runningOpID);
    } catch (error) {
      notifyError("Couldn't cancel the edit", error);
    }
  }

  async function useAsSource(op: VideoEditOperation) {
    if (!op.resultArtifactId || !op.resultUrl) return;
    const previousURL = source.url;
    let nextSource: VideoEditSourceInfo = {
      ...source,
      artifactId: op.resultArtifactId,
      url: op.resultUrl,
      mimeType: op.resultMimeType || source.mimeType,
      width: op.resultWidth || op.reframe?.output.width || source.width,
      height: op.resultHeight || op.reframe?.output.height || source.height,
      durationSeconds: op.resultDurationSeconds || source.durationSeconds,
      thumbnails: [],
      notices: op.notices || [],
    };
    try {
      nextSource = await AppBindings.ResolveVideoEditInput(sessionID, op.resultArtifactId);
    } catch (error) {
      notifyError("Couldn't use the result as the source", error);
      return;
    }
    setSource(nextSource);
    if (previousURL && previousURL !== props.handle.source.url && previousURL !== nextSource.url) releaseVideoPreview(previousURL);
    const nextParams = defaultVideoReframeParams(sourceForParams(nextSource), params.aspectRatio);
    const nextTrim = defaultVideoTrimDraft();
    setParams(nextParams);
    setBaseline(nextParams);
    setTrimDraft(nextTrim);
    setTrimBaseline(nextTrim);
    setSpeedDraft(defaultVideoSpeedDraft());
    setSpeedBaseline(defaultVideoSpeedDraft());
    setUndoStack([]);
    setRedoStack([]);
    setTrimUndoStack([]);
    setTrimRedoStack([]);
    setSpeedUndoStack([]);
    setSpeedRedoStack([]);
    setSelectedMarkerIndex(0);
    setSelectedCutIndex(-1);
    setSelectedSpeedIndex(-1);
    setCurrentTime(0);
    setCompareOpID('');
  }

  async function editFraming(op: VideoEditOperation) {
    if (!op.reframe || !op.inputArtifactId || busy) return;
    try {
      const input = await AppBindings.ResolveVideoEditInput(sessionID, op.inputArtifactId);
      const next = validateVideoReframe(op.reframe);
      setSource(input);
      setTool('reframe');
      setParams(next);
      setBaseline(next);
      setSelectedMarkerIndex(0);
      setCurrentTime(0);
      setPlaying(false);
      setUndoStack([]);
      setRedoStack([]);
    } catch (error) {
      notifyError("Couldn't open the framing editor", error);
    }
  }

  // editCuts is editFraming's trim sibling: restore the op's cut set onto its
  // input clip so the user can adjust and re-render it.
  async function editCuts(op: VideoEditOperation) {
    if (!op.trim || !op.inputArtifactId || busy) return;
    try {
      const input = await AppBindings.ResolveVideoEditInput(sessionID, op.inputArtifactId);
      const draft = draftFromSegments(validateVideoTrimParams(op.trim).segments, sourceForParams(input).durationSeconds);
      setSource(input);
      setTool('trim');
      setTrimDraft(draft);
      setTrimBaseline(draft);
      setSelectedCutIndex(-1);
      setCurrentTime(0);
      setPlaying(false);
      setTrimUndoStack([]);
      setTrimRedoStack([]);
    } catch (error) {
      notifyError("Couldn't open the cut editor", error);
    }
  }

  // editSpeed is editCuts' speed sibling: restore the op's ranges onto its
  // input clip so the user can adjust and re-render them.
  async function editSpeed(op: VideoEditOperation) {
    if (!op.speed || !op.inputArtifactId || busy) return;
    try {
      const input = await AppBindings.ResolveVideoEditInput(sessionID, op.inputArtifactId);
      const draft = validateVideoSpeedParams(op.speed).ranges;
      setSource(input);
      setTool('speed');
      setSpeedDraft(draft);
      setSpeedBaseline(draft);
      setSelectedSpeedIndex(-1);
      setCurrentTime(0);
      setPlaying(false);
      setSpeedUndoStack([]);
      setSpeedRedoStack([]);
    } catch (error) {
      notifyError("Couldn't open the speed editor", error);
    }
  }

  useEffect(() => {
    const keydown = (event: KeyboardEvent) => {
      if (props.suspended) return;
      const target = event.target as HTMLElement | null;
      if (event.defaultPrevented || target?.closest('[role="dialog"]') || target?.isContentEditable ||
        (target && ['INPUT', 'TEXTAREA', 'SELECT', 'BUTTON'].includes(target.tagName))) return;
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'z' && !busy) {
        event.preventDefault();
        if (tool === 'trim') {
          if (event.shiftKey) redoTrim(); else undoTrim();
        } else if (tool === 'speed') {
          if (event.shiftKey) redoSpeed(); else undoSpeed();
        } else if (event.shiftKey) redo(); else undo();
      } else if (event.key === ' ') {
        event.preventDefault();
        setPlaying((value) => !value);
      } else if (event.key.startsWith('Arrow') && !busy) {
        event.preventDefault();
        if (tool === 'trim') {
          // Arrows retime the selected cut by one frame (shift: ten).
          const step = event.shiftKey ? 10 : 1;
          nudgeSelectedCut(event.key === 'ArrowLeft' ? -step : event.key === 'ArrowRight' ? step : 0);
          return;
        }
        if (tool === 'speed') {
          // Arrows slide the selected range by one frame (shift: ten).
          const step = event.shiftKey ? 10 : 1;
          nudgeSelectedSpeedRange((event.key === 'ArrowLeft' ? -step : event.key === 'ArrowRight' ? step : 0) / 30);
          return;
        }
        const step = event.shiftKey ? 10 : 1;
        nudgeSelected(event.key === 'ArrowLeft' ? -step : event.key === 'ArrowRight' ? step : 0,
          event.key === 'ArrowUp' ? -step : event.key === 'ArrowDown' ? step : 0);
      }
    };
    window.addEventListener('keydown', keydown);
    return () => window.removeEventListener('keydown', keydown);
  }, [props.suspended, tool, params, busy, undoStack, redoStack, selectedMarkerIndex, trimDraft, trimUndoStack, trimRedoStack, selectedCutIndex,
    speedDraft, speedUndoStack, speedRedoStack, selectedSpeedIndex, speedSource.durationSeconds]);

  async function addToOriginal(op: VideoEditOperation) {
    if (!sessionID || op.adoptedAt) return;
    setAdoptingID(op.id);
    try {
      await AppBindings.AddEditResultToConversation(sessionID, op.id);
      setSession((current) => {
        if (!current) return current;
        return {...current, operations: current.operations.map((item) => item.id === op.id ? {...item, adoptedAt: new Date().toISOString()} : item)};
      });
      if (parentIDRef.current) props.onResultAdded?.(parentIDRef.current);
      notifySuccess('Added to the conversation', {message: 'Edited video'});
    } catch (error) {
      notifyError("Couldn't add to the conversation", error);
    } finally {
      setAdoptingID('');
    }
  }

  async function download(op: VideoEditOperation) {
    if (!op.resultUrl) return;
    // trackSave owns the whole save-dialog outcome (saved / cancelled / failed)
    // as toasts and never rejects.
    await trackSave('video', AppBindings.SaveVideo(main.SaveVideoRequest.createFrom({path: op.resultUrl, suggestedName: op.trim ? 'trimmed-video.mp4' : op.speed ? 'retimed-video.mp4' : 'reframed-video.mp4'})));
  }

  // Delete one edit from the session — its turn and the files it owns (the
  // clip, its poster, its filmstrip tiles). When the deleted result is the
  // clip on the stage, fall back to the session's own source copy with
  // defaults re-derived for it (the same rebase "Use as source" performs);
  // the filmstrip thumbnails re-resolve in the background.
  async function deleteOp(op: VideoEditOperation) {
    if (!sessionID || deletingID) return;
    setDeletingID(op.id);
    try {
      await AppBindings.DeleteEditOperation(sessionID, op.id);
      eventOperations.current.delete(op.id);
      setSession((current) => {
        if (!current) return current;
        const operations = current.operations.filter((item) => item.id !== op.id);
        return {...current, operations, runningOperationId: operations.find((item) => !terminalStatus(item.status))?.id || ''};
      });
      setCompareOpID((current) => (current === op.id ? '' : current));
      if (op.resultArtifactId && source.artifactId === op.resultArtifactId) {
        const fallback = session?.source;
        if (fallback?.artifactId && fallback.url) {
          const next = defaultVideoReframeParams(sourceForParams(fallback), params.aspectRatio);
          const nextTrim = defaultVideoTrimDraft();
          setSource({...fallback, thumbnails: [], notices: []});
          setParams(next);
          setBaseline(next);
          setTrimDraft(nextTrim);
          setTrimBaseline(nextTrim);
          setSpeedDraft(defaultVideoSpeedDraft());
          setSpeedBaseline(defaultVideoSpeedDraft());
          setUndoStack([]);
          setRedoStack([]);
          setTrimUndoStack([]);
          setTrimRedoStack([]);
          setSpeedUndoStack([]);
          setSpeedRedoStack([]);
          setSelectedMarkerIndex(0);
          setSelectedCutIndex(-1);
          setSelectedSpeedIndex(-1);
          setCurrentTime(0);
          setPlaying(false);
          void AppBindings.ResolveVideoEditInput(sessionID, fallback.artifactId)
            .then((resolved) => setSource(resolved))
            .catch(() => {});
        }
      }
    } catch (error) {
      notifyError("Couldn't delete the edit", error);
    } finally {
      setDeletingID('');
    }
  }

  return (
    <section className="video-editor">
      <EditorHeader
        title="Video Editor"
        sessionID={sessionID || undefined}
        parentAvailable={session?.parentAvailable}
        parentConversationID={session?.parentConversationId ?? parentID}
        busyLabel={busy ? (runningOp?.progress ? `${Math.round(runningOp.progress * 100)}%` : 'rendering…') : ''}
        onClose={props.onClose}
        onOpenParent={props.onOpenParent}
      />

      {loadError ? <div className="editor-error">{loadError}</div> : null}

      <div className="editor-body">
        <div className="video-editor-main">
          {tool === 'trim' ? (
            <VideoTrimStage
              sourceUrl={source.url}
              currentTime={currentTime}
              playing={playing}
              muted={previewMuted}
              skipRanges={skipRangesForPlayback(trimDraft, duration)}
              duration={duration}
              onTimeChange={(time) => setCurrentTime(Math.min(duration, Math.max(0, time)))}
              onPlayingChange={setPlaying}
              onMutedChange={setPreviewMuted}
            />
          ) : tool === 'speed' ? (
            <VideoSpeedStage
              sourceUrl={source.url}
              currentTime={currentTime}
              playing={playing}
              muted={previewMuted}
              draft={speedDraft}
              duration={speedSource.durationSeconds}
              onTimeChange={(time) => setCurrentTime(Math.min(speedSource.durationSeconds, Math.max(0, time)))}
              onPlayingChange={setPlaying}
              onMutedChange={setPreviewMuted}
            />
          ) : (
            <VideoStage
              sourceUrl={source.url}
              params={params}
              currentTime={currentTime}
              playing={playing}
              muted={previewMuted}
              busy={busy}
              selectedMarkerIndex={selectedMarkerIndex}
              onTimeChange={(time) => setCurrentTime(Math.min(duration, Math.max(0, time)))}
              onPlayingChange={setPlaying}
              onMutedChange={setPreviewMuted}
              onCommitFraming={commitFraming}
              onSelectMarker={setSelectedMarkerIndex}
            />
          )}
          {tool === 'trim' ? (
            <VideoTrimTimeline
              draft={trimDraft}
              duration={duration}
              currentTime={currentTime}
              playing={playing}
              muted={previewMuted}
              busy={busy}
              selectedCutIndex={selectedCutIndex}
              thumbnails={source.thumbnails || []}
              onSeek={(time) => {
                setPlaying(false);
                setCurrentTime(Math.min(duration, Math.max(0, time)));
              }}
              onTogglePlay={() => setPlaying((value) => !value)}
              onToggleMuted={() => setPreviewMuted((value) => !value)}
              onAddCut={addCutAtPlayhead}
              onDeleteCut={deleteSelectedCut}
              onSelectCut={setSelectedCutIndex}
              onMoveCut={moveCutAt}
              onCommitCutTime={finishCutMove}
              onCancelCutMove={cancelCutMove}
              onToggleRegionRemoved={togglePlayheadRegion}
            />
          ) : tool === 'speed' ? (
            <VideoSpeedTimeline
              draft={speedDraft}
              duration={speedSource.durationSeconds}
              currentTime={currentTime}
              playing={playing}
              muted={previewMuted}
              busy={busy}
              selectedIndex={selectedSpeedIndex}
              thumbnails={source.thumbnails || []}
              onSeek={(time) => {
                setPlaying(false);
                setCurrentTime(Math.min(speedSource.durationSeconds, Math.max(0, time)));
                setSelectedSpeedIndex(-1);
              }}
              onTogglePlay={() => setPlaying((value) => !value)}
              onToggleMuted={() => setPreviewMuted((value) => !value)}
              onAddRange={addSpeedRangeAtPlayhead}
              onRemoveRange={removeSelectedSpeedRange}
              onSelectRange={setSelectedSpeedIndex}
              onDragStart={beginSpeedDrag}
              onDragMove={dragSpeedTo}
              onDragEnd={finishSpeedDrag}
            />
          ) : (
            <VideoTimeline
              params={params}
              currentTime={currentTime}
              playing={playing}
              muted={previewMuted}
              busy={busy}
              selectedMarkerIndex={selectedMarkerIndex}
              thumbnails={source.thumbnails || []}
              onSeek={(time) => {
                setPlaying(false);
                setCurrentTime(Math.min(duration, Math.max(0, time)));
              }}
              onTogglePlay={() => setPlaying((value) => !value)}
              onToggleMuted={() => setPreviewMuted((value) => !value)}
              onAddMarker={() => commitFraming(currentTime, evaluateVideoReframe(params, currentTime))}
              onSelectMarker={setSelectedMarkerIndex}
              onMoveMarker={moveMarker}
              onCommitMarkerTime={finishMoveMarker}
              onCancelMarkerMove={cancelMoveMarker}
              onDeleteMarker={deleteMarker}
              onSetInterpolation={setInterpolation}
            />
          )}
        </div>

        <aside className="editor-inspector video-inspector">
          <div className="editor-tool-selector" role="group" aria-label="Editing tool">
            <button type="button" className={tool === 'trim' ? 'active' : ''} aria-pressed={tool === 'trim'} disabled={busy} onClick={() => setTool('trim')}>Trim &amp; cut</button>
            <button type="button" className={tool === 'speed' ? 'active' : ''} aria-pressed={tool === 'speed'} disabled={busy} onClick={() => setTool('speed')}>Speed</button>
            <button type="button" className={tool === 'reframe' ? 'active' : ''} aria-pressed={tool === 'reframe'} disabled={busy} onClick={() => setTool('reframe')}>Reframe</button>
          </div>
          {tool === 'trim' ? <>
            <div className="video-framing-summary" aria-live="polite">
              <strong>{trimKept.toFixed(1)}s of {duration.toFixed(1)}s kept</strong>
              <span>{trimSegments.length} kept · {trimRegions.filter((region) => region.removed).length} removed</span>
            </div>
            <div className="video-framing-summary">
              <span>
                Playhead in region {playheadRegion + 1} of {trimRegions.length} · {formatTime(trimRegions[playheadRegion]?.start ?? 0)} – {formatTime(trimRegions[playheadRegion]?.end ?? 0)}
                {trimRegions[playheadRegion]?.removed ? ' · removed' : ''}
              </span>
            </div>
            <div className="editor-tool-group">
              <button type="button" disabled={busy} onClick={togglePlayheadRegion}>
                {trimRegions[playheadRegion]?.removed ? 'Keep at playhead' : 'Remove at playhead'}
              </button>
            </div>
            <p className="hint">⚑ adds a cut at the playhead, ✂ removes the range it sits in. Playback skips removed footage.</p>
            <div className="editor-tool-group">
              <button type="button" disabled={busy || !trimUndoStack.length} onClick={undoTrim}>Undo</button>
              <button type="button" disabled={busy || !trimRedoStack.length} onClick={redoTrim}>Redo</button>
              <button type="button" disabled={busy} onClick={resetTrimDraft}>Reset</button>
            </div>
            {trimNoOp ? <span className="hint">Nothing is marked for removal yet — add cuts and remove the ranges you don't want.</span> : null}
            <button
              type="button"
              className="editor-generate"
              disabled={busy || Boolean(loadError) || trimNoOp}
              onClick={() => void submit()}
            >
              {loading ? 'Loading…' : busy ? 'Rendering…' : 'Trim video'}
            </button>
          </> : tool === 'speed' ? <>
            <StageSourceNote tool="speed" duration={speedSource.durationSeconds} newestResult={newestResult} stageShowsNewestResult={stageShowsNewestResult} busy={busy} onAdopt={(op) => void useAsSource(op)} />
            <div className="video-framing-summary" aria-live="polite">
              <strong>Renders {formatClock(speedOutput)}</strong>
              <span>{speedDraft.length ? videoSpeedSummary(speedDraft, speedSource.durationSeconds) : 'Normal speed'}</span>
            </div>
            <div className="video-framing-summary">
              <strong>{selectedSpeedRange ? `Range ${selectedSpeedIndex + 1} of ${speedDraft.length}` : 'Whole clip'}</strong>
              <span>
                {selectedSpeedRange
                  ? `${formatClock(selectedSpeedRange.startSeconds)} – ${formatClock(selectedSpeedRange.endSeconds)} · renders ${formatClock(rangeRenderedSeconds(selectedSpeedRange))}`
                  : speedDraft.length > 0 ? `${speedDraft.length} ranges set — select one on the timeline to edit it` : 'One speed for the entire clip'}
              </span>
            </div>
            <div className="video-speed-presets" role="group" aria-label="Playback speed">
              {videoSpeedPresets.map((preset) => (
                <button key={preset} type="button" className={speedTarget === preset ? 'active' : ''} disabled={busy} onClick={() => applySpeed(preset)}>
                  {formatVideoSpeed(preset)}
                </button>
              ))}
            </div>
            <label className="field" htmlFor="video-speed-value" title="Playback multiplier: 2 plays twice as fast, 0.5 at half speed (slow motion); 1 is normal speed">
              Speed
              <CommitField id="video-speed-value" value={formatVideoSpeedNumber(speedTarget)} disabled={busy} onCommit={(text) => applySpeed(Number.parseFloat(text))} />
            </label>
            {selectedSpeedRange ? (
              <div className="two-column">
                <label className="field" htmlFor="video-speed-start">
                  Start (s)
                  <CommitField id="video-speed-start" value={String(Math.round(selectedSpeedRange.startSeconds * 1000) / 1000)} disabled={busy} onCommit={(text) => setSpeedRangeBound('in', text)} />
                </label>
                <label className="field" htmlFor="video-speed-end">
                  End (s)
                  <CommitField id="video-speed-end" value={String(Math.round(selectedSpeedRange.endSeconds * 1000) / 1000)} disabled={busy} onCommit={(text) => setSpeedRangeBound('out', text)} />
                </label>
              </div>
            ) : null}
            <div className="editor-tool-group">
              <button type="button" disabled={busy || speedDraft.length >= maxVideoSpeedRanges} onClick={addSpeedRangeAtPlayhead}>＋ Range at playhead</button>
              <button type="button" disabled={busy || selectedSpeedIndex < 0} onClick={removeSelectedSpeedRange}>－ Remove range</button>
            </div>
            <p className="hint">Pick a speed for the whole clip, or add a range to retime part of it — footage outside every range plays at normal speed. On the timeline, drag a range to move it, drag an edge to resize it, click it to select. The preview plays at each range's speed; slow motion repeats frames rather than interpolating them.</p>
            <div className="editor-tool-group">
              <button type="button" disabled={busy || !speedUndoStack.length} onClick={undoSpeed}>Undo</button>
              <button type="button" disabled={busy || !speedRedoStack.length} onClick={redoSpeed}>Redo</button>
              <button type="button" disabled={busy} onClick={resetSpeedDraft}>Reset</button>
            </div>
            <button
              type="button"
              className="editor-generate"
              disabled={busy || Boolean(loadError) || speedNoOp}
              onClick={() => void submit()}
            >
              {loading ? 'Loading…' : busy ? 'Rendering…' : 'Change speed'}
            </button>
          </> : <>
          <StageSourceNote tool="reframe" duration={duration} newestResult={newestResult} stageShowsNewestResult={stageShowsNewestResult} busy={busy} onAdopt={(op) => void useAsSource(op)} />
          <div className="field">
            <label htmlFor="video-aspect">Aspect ratio</label>
            <select id="video-aspect" value={params.aspectRatio} disabled={busy} onChange={(event) => changeAspect(event.target.value as VideoReframeAspectRatio)}>
              {videoReframeAspects.map((aspect) => <option key={aspect} value={aspect}>{aspect}</option>)}
            </select>
          </div>
          <div className="field">
            <label htmlFor="video-output">Output size</label>
            <select id="video-output" value={outputPreset} disabled={busy} onChange={(event) => changeOutput(event.target.value as VideoOutputPreset)}>
              <option value="source">Source crop</option>
              <option value="720p">720p</option>
              <option value="1080p">1080p</option>
            </select>
          </div>
          <div className="video-framing-summary">
            <strong>{selectedRect.width} x {selectedRect.height}</strong>
            <span>Marker {selectedMarkerIndex + 1} of {params.markers.length}</span>
          </div>
          <div className="two-column">
            <label className="field" htmlFor="video-marker-x">
              X
              <input id="video-marker-x" type="number" value={Math.round(selectedRect.x)} disabled={busy} onChange={(event) => setSelectedXY('x', Number(event.target.value))} />
            </label>
            <label className="field" htmlFor="video-marker-y">
              Y
              <input id="video-marker-y" type="number" value={Math.round(selectedRect.y)} disabled={busy} onChange={(event) => setSelectedXY('y', Number(event.target.value))} />
            </label>
          </div>
          <div className="editor-tool-group">
            <button type="button" disabled={busy} onClick={() => nudgeSelected(-1, 0)} title="Move left">←</button>
            <button type="button" disabled={busy} onClick={() => nudgeSelected(0, -1)} title="Move up">↑</button>
            <button type="button" disabled={busy} onClick={() => nudgeSelected(0, 1)} title="Move down">↓</button>
            <button type="button" disabled={busy} onClick={() => nudgeSelected(1, 0)} title="Move right">→</button>
          </div>
          <div className="editor-tool-group">
            <button type="button" disabled={busy || !undoStack.length} onClick={undo}>Undo</button>
            <button type="button" disabled={busy || !redoStack.length} onClick={redo}>Redo</button>
            <button type="button" disabled={busy} onClick={resetDraft}>Reset</button>
          </div>
          <button type="button" className="editor-generate" disabled={busy || Boolean(loadError)} onClick={() => void submit()}>
            {loading ? 'Loading…' : busy ? 'Rendering…' : 'Render video'}
          </button>
          </>}
          {[...(source.notices || []), ...(tool === 'reframe' ? outputNotice : [])].map((notice, index) => (
            <span key={index} className="editor-op-notice">{notice}</span>
          ))}
          {busy && runningOpID ? (
            <button type="button" className="editor-cancel" onClick={() => void cancelRunning()}>
              Cancel render
            </button>
          ) : null}
          <div className="editor-session-note">
            {sessionID ? 'Edits are saved.' : 'Your first render saves this edit.'}
          </div>
        </aside>
      </div>

      <EditsPanel
        count={ops.length}
        emptyText="No renders yet."
        bodyReservePx={editsPanelBodyReservePx}
      >
        <ul className="editor-op-list">
          {orderedOps.map((op) => (
              <Fragment key={op.id}>
                <li className={`editor-op editor-op-${op.status}${compareOpID === op.id ? ' selected' : ''}`}>
                  <button
                    type="button"
                    className="editor-op-thumb video-op-thumb"
                    onClick={() => setCompareOpID((current) => (current === op.id ? '' : op.id))}
                    aria-label={compareOpID === op.id ? 'Hide result preview' : 'Preview this result'}
                  >
                    {op.resultUrl ? <video src={op.resultUrl} poster={posterURL(op.resultUrl)} muted preload="metadata" /> : <span className="editor-op-thumb-empty">{statusLabel(op.status)}</span>}
                  </button>
                  <div className="editor-op-meta">
                    <span className="editor-op-title">{operationTitle(op)} · {statusLabel(op.status)}</span>
                    <span className="editor-op-sub">
                      {op.backend ? 'Local ffmpeg' : op.provider && op.model ? `${op.provider} · ${op.model}` : ''}
                      {op.resultDurationSeconds ? ` · ${formatTime(op.resultDurationSeconds)}` : ''}
                      {op.status === 'running' && op.progress ? ` · ${Math.round(op.progress * 100)}%` : ''}
                      {op.status === 'failed' && op.error ? ` - ${op.error}` : ''}
                    </span>
                    {(op.notices ?? []).map((notice, index) => <span key={index} className="editor-op-notice">{notice}</span>)}
                  </div>
                  <div className="editor-op-actions">
                    {op.reframe ? <button type="button" disabled={busy} onClick={() => void editFraming(op)}>Edit framing</button> : null}
                    {op.trim ? <button type="button" disabled={busy} onClick={() => void editCuts(op)}>Edit cuts</button> : null}
                    {op.speed ? <button type="button" disabled={busy} onClick={() => void editSpeed(op)}>Edit speed</button> : null}
                    {op.status === 'completed' ? (
                      <>
                        <button type="button" onClick={() => void useAsSource(op)} disabled={busy || source.artifactId === op.resultArtifactId}>Use as source</button>
                        <button type="button" onClick={() => void download(op)} disabled={!op.resultPath}>Download</button>
                        <button
                          type="button"
                          onClick={() => void addToOriginal(op)}
                          disabled={Boolean(op.adoptedAt) || adoptingID === op.id || (session ? !session.parentAvailable : true)}
                        >
                          {op.adoptedAt ? 'Added' : adoptingID === op.id ? 'Adding…' : 'Add to conversation'}
                        </button>
                      </>
                    ) : op.status === 'failed' || op.status === 'cancelled' ? (
                      <span className="editor-op-retry-hint">Adjust and render again</span>
                    ) : null}
                  </div>
                  <EditKebabMenu
                    label={`Options for ${operationTitle(op)}`}
                    disabled={busy || !sessionID || !terminalStatus(op.status) || deletingID !== ''}
                    deleteInProgress={deletingID === op.id}
                    onDelete={() => void deleteOp(op)}
                  />
                </li>
                {compareOpID === op.id && op.resultUrl ? (
                  <li className="editor-op-compare">
                    <div className="video-result-preview">
                      <video src={op.resultUrl} controls />
                    </div>
                  </li>
                ) : null}
              </Fragment>
            ))}
        </ul>
      </EditsPanel>
    </section>
  );
}

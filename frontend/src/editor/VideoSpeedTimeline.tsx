import {useRef} from 'react';
import {formatTime, pointerTime, VideoTimelineControls} from './VideoTimelineControls';
import {formatVideoSpeed, maxVideoSpeedRanges, rangeRenderedSeconds, VideoSpeedDraft} from './videoSpeedModel';

function clamp(value: number, min: number, max: number): number {
  if (max < min) return min;
  return Math.min(max, Math.max(min, value));
}

// VideoSpeedTimeline is the speed tool's timeline: the filmstrip with one
// tinted band per speed range over it, a pill naming its speed. A band's
// edges resize the range, its body slides it along the source, and a click
// selects it — the inspector's speed control then edits that range instead
// of the whole clip. The empty track seeks and clears the selection, as the
// trim tool's does. Everything stays in source time: what a range covers is
// what it retimes.
export function VideoSpeedTimeline(props: {
  draft: VideoSpeedDraft;
  duration: number;
  currentTime: number;
  playing: boolean;
  muted: boolean;
  busy: boolean;
  selectedIndex: number;
  thumbnails: string[];
  onSeek: (timeSeconds: number) => void;
  onTogglePlay: () => void;
  onToggleMuted: () => void;
  onAddRange: () => void;
  onRemoveRange: () => void;
  onSelectRange: (index: number) => void;
  // onDragMove reports where the dragged edge — or, for a sliding range, its
  // start — should land, in source seconds; the editor clamps and applies it.
  onDragStart: (index: number, kind: 'in' | 'out' | 'move') => void;
  onDragMove: (targetSeconds: number) => void;
  onDragEnd: (cancelled: boolean) => void;
}) {
  const trackRef = useRef<HTMLDivElement | null>(null);
  type Drag = {kind: 'edge'; edge: 'in' | 'out'} | {kind: 'move'; grabOffset: number};
  const dragRef = useRef<Drag | null>(null);
  // A press that dragged owns the selection; the click WebKit fires after it
  // must not re-select an index a merge may have shifted.
  const suppressClickRef = useRef(false);

  function seek(event: React.PointerEvent<HTMLDivElement>) {
    const track = trackRef.current;
    if (!track) return;
    props.onSeek(pointerTime(event, track, props.duration));
  }

  // edgeAt tells a band's resize zones (its outer 9px) from its body.
  function edgeAt(element: HTMLElement, clientX: number): 'in' | 'out' | null {
    const rect = element.getBoundingClientRect();
    const within = clientX - rect.left;
    if (within <= 9) return 'in';
    if (rect.width - within <= 9) return 'out';
    return null;
  }

  function beginRangeDrag(event: React.PointerEvent<HTMLButtonElement>, index: number) {
    // The band sits inside the seeking track; its press selects and drags.
    event.stopPropagation();
    props.onSelectRange(index);
    if (props.busy || event.button !== 0) return;
    const track = trackRef.current;
    if (!track) return;
    const time = pointerTime(event, track, props.duration);
    const edge = edgeAt(event.currentTarget, event.clientX);
    dragRef.current = edge ? {kind: 'edge', edge} : {kind: 'move', grabOffset: Math.max(0, time - props.draft[index].startSeconds)};
    suppressClickRef.current = true;
    props.onDragStart(index, edge ?? 'move');
    try {
      event.currentTarget.setPointerCapture(event.pointerId);
    } catch {
      // No active pointer to capture (a synthetic event, as in the smoke
      // run); the band's own release still ends the drag.
    }
    event.preventDefault();
  }

  function moveRangeDrag(event: React.PointerEvent<HTMLButtonElement>) {
    const drag = dragRef.current;
    const track = trackRef.current;
    if (!drag || !track) return;
    event.stopPropagation();
    const time = pointerTime(event, track, props.duration);
    props.onDragMove(drag.kind === 'move' ? time - drag.grabOffset : time);
    event.preventDefault();
  }

  function endRangeDrag(cancelled: boolean) {
    if (!dragRef.current) return;
    dragRef.current = null;
    props.onDragEnd(cancelled);
  }

  return (
    <div className="video-timeline">
      <VideoTimelineControls
        playing={props.playing}
        muted={props.muted}
        busy={props.busy}
        currentTime={props.currentTime}
        duration={props.duration}
        stepTargets={props.draft.flatMap((range) => [range.startSeconds, range.endSeconds])}
        hopLabel="range edge"
        onTogglePlay={props.onTogglePlay}
        onToggleMuted={props.onToggleMuted}
        onSeek={props.onSeek}
      >
        <button
          type="button"
          className="video-icon-button"
          onClick={props.onAddRange}
          disabled={props.busy || props.draft.length >= maxVideoSpeedRanges}
          aria-label="Add a speed range at the playhead"
          title="Add speed range at the playhead"
        >
          ⚑+
        </button>
        <button
          type="button"
          className="video-icon-button"
          disabled={props.busy || props.selectedIndex < 0}
          onClick={props.onRemoveRange}
          aria-label="Remove the selected speed range"
          title="Remove speed range (it plays at normal speed again)"
        >
          ⚑-
        </button>
      </VideoTimelineControls>
      <div
        ref={trackRef}
        className="video-timeline-track"
        onPointerDown={seek}
        onPointerMove={(event) => {
          if (event.buttons === 1) seek(event);
        }}
      >
        <div className="video-timeline-thumbs">
          {props.thumbnails.slice(0, 30).map((url, index) => (
            <img key={`${url}-${index}`} src={url} alt="" draggable={false} />
          ))}
        </div>
        {props.draft.map((range, index) => (
          <button
            key={`${range.startSeconds}-${index}`}
            type="button"
            className={`video-timeline-range speed${range.speed < 1 ? ' slow' : ''}${index === props.selectedIndex ? ' selected' : ''}`}
            style={{
              left: `${clamp(range.startSeconds / props.duration, 0, 1) * 100}%`,
              width: `${clamp((range.endSeconds - range.startSeconds) / props.duration, 0, 1) * 100}%`,
            }}
            title={`${formatVideoSpeed(range.speed)} from ${formatTime(range.startSeconds)} to ${formatTime(range.endSeconds)} — renders ${formatTime(rangeRenderedSeconds(range))}\nDrag to move · drag an edge to resize · select to edit its speed`}
            aria-label={`Speed range ${index + 1}, ${formatVideoSpeed(range.speed)} from ${formatTime(range.startSeconds)} to ${formatTime(range.endSeconds)}`}
            aria-pressed={index === props.selectedIndex}
            onPointerDown={(event) => beginRangeDrag(event, index)}
            onPointerMove={moveRangeDrag}
            onPointerUp={() => endRangeDrag(false)}
            onPointerCancel={() => endRangeDrag(true)}
            onLostPointerCapture={() => endRangeDrag(true)}
            onClick={(event) => {
              event.stopPropagation();
              if (suppressClickRef.current) {
                suppressClickRef.current = false;
                return;
              }
              props.onSelectRange(index);
            }}
          >
            <span className="video-timeline-range-edge in" aria-hidden="true" />
            <span className="video-timeline-range-pill">{formatVideoSpeed(range.speed)}</span>
            <span className="video-timeline-range-edge out" aria-hidden="true" />
          </button>
        ))}
        <div className="video-timeline-playhead" style={{left: `${props.duration ? clamp(props.currentTime / props.duration, 0, 1) * 100 : 0}%`}} />
      </div>
    </div>
  );
}

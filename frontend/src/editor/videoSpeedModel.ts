import {VideoReframeSource} from './videoReframe';

// The Speed tool's data model. The SUBMISSION contract mirrors the Go side
// (video_speed.go): retime ranges on the source timeline — each a stretch of
// source seconds with its own playback multiplier — where footage outside
// every range plays at normal speed. The editor works with the same ranges
// directly (there is no second representation to convert, unlike the trim
// tool's cut markers): a range moves by its body and resizes by its edges, and
// setting a range to 1x removes it, since it is no longer retimed.

export type VideoSpeedRange = {startSeconds: number; endSeconds: number; speed: number};

export type VideoSpeedParams = {
  version: 1;
  source: VideoReframeSource;
  ranges: VideoSpeedRange[];
};

export type VideoSpeedDraft = VideoSpeedRange[];

const timePrecision = 1000;
const cutEpsilon = 1 / timePrecision;

// Mirrors video_speed.go's constants; keep both sides in step. The multiplier
// range is transform_video's, so the chat tool and the editor agree.
export const videoSpeedMin = 0.25;
export const videoSpeedMax = 8;
export const maxVideoSpeedRanges = 20;
// Every segment the render cuts the source into — a range, or the normal-speed
// gap between two — renders at least this long.
export const videoSpeedMinRenderedSeconds = 0.1;
// A new range lands this long around the playhead, at this speed.
export const videoSpeedDefaultRangeSeconds = 2;
export const videoSpeedDefaultSpeed = 2;
export const videoSpeedPresets = [0.25, 0.5, 1, 1.5, 2, 4, 8];

function clamp(value: number, min: number, max: number): number {
  if (max < min) return min;
  return Math.min(max, Math.max(min, value));
}

function roundTime(value: number): number {
  return Math.round(value * timePrecision) / timePrecision;
}

function finite(...values: number[]): boolean {
  return values.every((value) => Number.isFinite(value));
}

function fail(message: string): never {
  throw new Error(`Invalid video speed params: ${message}`);
}

function finiteNumber(value: unknown, name: string): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) fail(`${name} must be finite`);
  return value;
}

function source(sourceLike: unknown): VideoReframeSource {
  if (!sourceLike || typeof sourceLike !== 'object') fail('source must be an object');
  const record = sourceLike as Record<string, unknown>;
  const width = finiteNumber(record.width, 'source.width');
  const height = finiteNumber(record.height, 'source.height');
  const durationSeconds = finiteNumber(record.durationSeconds, 'source.durationSeconds');
  if (width < 2 || height < 2) fail('source dimensions must be at least 2');
  if (durationSeconds <= 0) fail('source.durationSeconds must be positive');
  return {width, height, durationSeconds};
}

// validateVideoSpeedParams is the frontend mirror of Go's validateVideoSpeed.
export function validateVideoSpeedParams(params: unknown): VideoSpeedParams {
  if (!params || typeof params !== 'object') fail('params must be an object');
  const record = params as Record<string, unknown>;
  if (record.version !== 1) fail('version must be 1');
  const validSource = source(record.source);
  if (!Array.isArray(record.ranges) || record.ranges.length < 1 || record.ranges.length > maxVideoSpeedRanges) {
    fail(`ranges must contain 1 to ${maxVideoSpeedRanges} entries`);
  }
  const parsed = record.ranges.map((value, index) => {
    if (!value || typeof value !== 'object') fail(`ranges[${index}] must be an object`);
    const range = value as Record<string, unknown>;
    return {
      startSeconds: finiteNumber(range.startSeconds, `ranges[${index}].startSeconds`),
      endSeconds: finiteNumber(range.endSeconds, `ranges[${index}].endSeconds`),
      speed: finiteNumber(range.speed, `ranges[${index}].speed`),
    };
  }).sort((a, b) => a.startSeconds - b.startSeconds);
  let cursor = 0;
  parsed.forEach((range, index) => {
    if (range.startSeconds < 0 || range.endSeconds > validSource.durationSeconds || range.startSeconds >= range.endSeconds) {
      fail(`ranges[${index}] must be a non-empty range inside the source duration`);
    }
    const gap = range.startSeconds - cursor;
    if (gap < -0.001) {
      fail('ranges must not overlap');
    } else if (gap > 0 && gap < videoSpeedMinRenderedSeconds) {
      fail(`the normal-speed gap before ranges[${index}] is too short`);
    }
    if (range.speed < videoSpeedMin || range.speed > videoSpeedMax) {
      fail(`ranges[${index}].speed must be a playback multiplier between ${videoSpeedMin} and ${videoSpeedMax}`);
    }
    if (range.speed === 1) fail(`ranges[${index}].speed must not be 1 — footage outside every range already plays at normal speed`);
    if (renderedSeconds(range.endSeconds - range.startSeconds, range.speed) < videoSpeedMinRenderedSeconds) {
      fail(`ranges[${index}] must render at least ${videoSpeedMinRenderedSeconds}s at its speed`);
    }
    cursor = range.endSeconds;
  });
  return {version: 1, source: validSource, ranges: parsed};
}

export function defaultVideoSpeedDraft(): VideoSpeedDraft {
  return [];
}

export function cloneSpeedDraft(draft: VideoSpeedDraft): VideoSpeedDraft {
  return draft.map((range) => ({...range}));
}

export function sameSpeedDraft(a: VideoSpeedDraft, b: VideoSpeedDraft): boolean {
  return JSON.stringify(a) === JSON.stringify(b);
}

// renderedSeconds is a source stretch's length on the output timeline.
export function renderedSeconds(lengthSeconds: number, speed: number): number {
  return Math.max(0, lengthSeconds) / speed;
}

export function rangeRenderedSeconds(range: VideoSpeedRange): number {
  return renderedSeconds(range.endSeconds - range.startSeconds, range.speed);
}

// videoSpeedOutputSeconds is the render's length: the source with each range's
// stretch replaced by that stretch divided by its speed.
export function videoSpeedOutputSeconds(draft: VideoSpeedDraft, duration: number): number {
  return Math.max(0, duration + draft.reduce((total, range) => total + rangeRenderedSeconds(range) - (range.endSeconds - range.startSeconds), 0));
}

// clampVideoSpeed pulls a multiplier into the supported range; a non-finite
// request is no retime at all.
export function clampVideoSpeed(speed: number): number {
  if (!finite(speed)) return 1;
  return clamp(speed, videoSpeedMin, videoSpeedMax);
}

export function speedAt(draft: VideoSpeedDraft, timeSeconds: number): number {
  const index = rangeIndexAt(draft, timeSeconds);
  return index < 0 ? 1 : draft[index].speed;
}

// rangeIndexAt maps a source time onto the range holding it, or -1.
export function rangeIndexAt(draft: VideoSpeedDraft, timeSeconds: number): number {
  return draft.findIndex((range) => timeSeconds >= range.startSeconds - cutEpsilon && timeSeconds < range.endSeconds - cutEpsilon);
}

// normalize sorts the ranges, rounds their bounds to the millisecond, drops
// the degenerate ones, and merges touching neighbours that share a speed —
// dragging a range onto its equal-speed twin yields one range, as the wire
// contract reads it.
function normalize(ranges: VideoSpeedRange[]): VideoSpeedDraft {
  const sorted = ranges
    .filter((range) => finite(range.startSeconds, range.endSeconds, range.speed) && range.speed > 0 && range.endSeconds - range.startSeconds > cutEpsilon)
    .map((range) => ({startSeconds: roundTime(range.startSeconds), endSeconds: roundTime(range.endSeconds), speed: range.speed}))
    .sort((a, b) => a.startSeconds - b.startSeconds);
  const merged: VideoSpeedRange[] = [];
  for (const range of sorted) {
    const previous = merged[merged.length - 1];
    if (previous && previous.speed === range.speed && Math.abs(previous.endSeconds - range.startSeconds) < cutEpsilon) {
      previous.endSeconds = Math.max(previous.endSeconds, range.endSeconds);
      continue;
    }
    merged.push({...range});
  }
  return merged;
}

// setWholeClipSpeed retimes the whole clip with one range, replacing whatever
// ranges the draft held; 1x clears them.
export function setWholeClipSpeed(draft: VideoSpeedDraft, duration: number, speed: number): VideoSpeedDraft {
  if (!finite(speed)) return cloneSpeedDraft(draft);
  if (speed === 1) return [];
  return normalize([{startSeconds: 0, endSeconds: duration, speed: clampVideoSpeed(speed)}]);
}

// setSpeedRangeSpeed changes one range's multiplier — clamped into the
// supported range and to what its length can still render at the minimum. 1x
// removes the range: footage outside every range plays at normal speed.
export function setSpeedRangeSpeed(draft: VideoSpeedDraft, index: number, speed: number): VideoSpeedDraft {
  const range = draft[index];
  if (!range || !finite(speed)) return cloneSpeedDraft(draft);
  if (speed === 1) return normalize(draft.filter((_, position) => position !== index));
  // Rounded to four decimals: the length's own ceiling is a quotient
  // (0.3s / 0.1s) that must not read as 2.9999999999999996 in the inspector.
  const ceiling = Math.round(((range.endSeconds - range.startSeconds) / videoSpeedMinRenderedSeconds) * 1e4) / 1e4;
  const rate = Math.min(clampVideoSpeed(speed), ceiling);
  return normalize(draft.map((candidate, position) => (position === index ? {...candidate, speed: rate} : candidate)));
}

// addSpeedRange lays a new default range in the free stretch of source around
// the playhead and reports where it landed, so the editor can select it. A
// playhead already inside a range selects that range instead; a stretch too
// small to hold the range (or a full draft) adds nothing (null).
export function addSpeedRange(draft: VideoSpeedDraft, duration: number, timeSeconds: number): {draft: VideoSpeedDraft; index: number} | null {
  if (!finite(timeSeconds) || draft.length >= maxVideoSpeedRanges) return null;
  const at = clamp(timeSeconds, 0, duration);
  const existing = rangeIndexAt(draft, at);
  if (existing >= 0) return {draft: cloneSpeedDraft(draft), index: existing};
  // The free stretch around the playhead runs from the range before it to
  // the range after.
  let lower = 0;
  let upper = duration;
  for (const range of draft) {
    if (range.endSeconds <= at) lower = range.endSeconds;
    if (range.startSeconds > at) {
      upper = range.startSeconds;
      break;
    }
  }
  const free = upper - lower;
  // The range centers on the playhead; a leftover that would be a sliver on
  // either side gives way to touching that neighbour instead.
  let length = videoSpeedDefaultRangeSeconds;
  if (free - length < 2 * videoSpeedMinRenderedSeconds) length = free;
  if (renderedSeconds(length, videoSpeedDefaultSpeed) < videoSpeedMinRenderedSeconds) return null;
  let start = clamp(at - length / 2, lower, upper - length);
  if (start - lower < videoSpeedMinRenderedSeconds) start = lower;
  if (upper - (start + length) < videoSpeedMinRenderedSeconds) start = upper - length;
  const next = normalize([...draft, {startSeconds: start, endSeconds: start + length, speed: videoSpeedDefaultSpeed}]);
  return {draft: next, index: rangeIndexAt(next, at)};
}

export function removeSpeedRange(draft: VideoSpeedDraft, index: number): VideoSpeedDraft {
  if (index < 0 || index >= draft.length) return cloneSpeedDraft(draft);
  return normalize(draft.filter((_, position) => position !== index));
}

// setSpeedRangeEdge drags one edge of a range. The edge stops at its
// neighbours — or the clip's own start and end — and at the length that still
// renders the minimum, and snaps to a bound it comes within the minimum gap
// of: the normal-speed footage between two ranges, or before the first and
// after the last, is either a real stretch or none (the wire contract refuses
// a sliver), so touching is the only way to leave no gap.
export function setSpeedRangeEdge(draft: VideoSpeedDraft, duration: number, index: number, edge: 'in' | 'out', timeSeconds: number): VideoSpeedDraft {
  const range = draft[index];
  if (!range || !finite(timeSeconds)) return cloneSpeedDraft(draft);
  const minLength = videoSpeedMinRenderedSeconds * range.speed;
  const previous = draft[index - 1];
  const next = draft[index + 1];
  let updated: VideoSpeedRange;
  if (edge === 'in') {
    const bound = previous ? previous.endSeconds : 0;
    let start = clamp(roundTime(timeSeconds), bound, range.endSeconds - minLength);
    if (start - bound < videoSpeedMinRenderedSeconds) start = bound;
    updated = {...range, startSeconds: start};
  } else {
    const bound = next ? next.startSeconds : duration;
    let end = clamp(roundTime(timeSeconds), range.startSeconds + minLength, bound);
    if (bound - end < videoSpeedMinRenderedSeconds) end = bound;
    updated = {...range, endSeconds: end};
  }
  return normalize(draft.map((candidate, position) => (position === index ? updated : candidate)));
}

// moveSpeedRange slides a range along the source between its neighbours (or
// the clip's own ends), under the same snapping rule as an edge drag.
export function moveSpeedRange(draft: VideoSpeedDraft, duration: number, index: number, startSeconds: number): VideoSpeedDraft {
  const range = draft[index];
  if (!range || !finite(startSeconds)) return cloneSpeedDraft(draft);
  const length = range.endSeconds - range.startSeconds;
  const lower = draft[index - 1] ? draft[index - 1].endSeconds : 0;
  const upper = draft[index + 1] ? draft[index + 1].startSeconds : duration;
  let start = clamp(roundTime(startSeconds), lower, upper - length);
  if (start - lower < videoSpeedMinRenderedSeconds) {
    start = lower;
  } else if (upper - (start + length) < videoSpeedMinRenderedSeconds) {
    start = upper - length;
  }
  return normalize(draft.map((candidate, position) => (position === index ? {...range, startSeconds: start, endSeconds: start + length} : candidate)));
}

// nudgeSpeedRange slides a range by a number of source seconds (the arrow
// keys' frame steps).
export function nudgeSpeedRange(draft: VideoSpeedDraft, duration: number, index: number, seconds: number): VideoSpeedDraft {
  const range = draft[index];
  if (!range || seconds === 0) return cloneSpeedDraft(draft);
  return moveSpeedRange(draft, duration, index, range.startSeconds + seconds);
}

function trimNumber(value: number): string {
  return String(Number(value.toFixed(3)));
}

// formatVideoSpeedNumber words a multiplier for an input field ("2", "0.5",
// "1.75"); formatVideoSpeed adds the × the inspector and the op title read.
export function formatVideoSpeedNumber(speed: number): string {
  return trimNumber(speed);
}

export function formatVideoSpeed(speed: number): string {
  return `${formatVideoSpeedNumber(speed)}×`;
}

// nearestRangeEdgeIndex finds the range whose edge sits closest to a source
// time — how a drag keeps hold of its range after a merge shifted the indexes.
export function nearestRangeEdgeIndex(draft: VideoSpeedDraft, edge: 'in' | 'out', timeSeconds: number): number {
  let nearest = -1;
  let distance = Number.POSITIVE_INFINITY;
  draft.forEach((range, index) => {
    const gap = Math.abs((edge === 'in' ? range.startSeconds : range.endSeconds) - timeSeconds);
    if (gap < distance) {
      nearest = index;
      distance = gap;
    }
  });
  return nearest;
}

// videoSpeedSummary mirrors Go's videoSpeedSummary, the op row's digest:
// "2× whole clip", or one phrase per range.
export function videoSpeedSummary(draft: VideoSpeedDraft, duration: number): string {
  if (draft.length === 1 && draft[0].startSeconds <= 0 && draft[0].endSeconds >= duration) return `${formatVideoSpeed(draft[0].speed)} whole clip`;
  return draft.map((range) => `${formatVideoSpeed(range.speed)} from ${trimNumber(range.startSeconds)}s to ${trimNumber(range.endSeconds)}s`).join(', ');
}

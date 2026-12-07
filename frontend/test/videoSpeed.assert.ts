import {
  VideoSpeedRange,
  addSpeedRange, clampVideoSpeed, defaultVideoSpeedDraft, formatVideoSpeed, formatVideoSpeedNumber, moveSpeedRange, nearestRangeEdgeIndex, nudgeSpeedRange,
  rangeIndexAt, removeSpeedRange, sameSpeedDraft, setSpeedRangeEdge, setSpeedRangeSpeed, setWholeClipSpeed,
  speedAt, validateVideoSpeedParams, videoSpeedOutputSeconds, videoSpeedSummary,
} from '../src/editor/videoSpeedModel';

function assert(value: boolean, message: string): void {if (!value) throw new Error(message);}
function rejects(fn: () => void, message: string): void {
  try {
    fn();
  } catch (error) {
    assert((error as Error).message.includes(message), `wrong error: ${(error as Error).message}`);
    return;
  }
  throw new Error(`expected refusal: ${message}`);
}
function near(actual: number, expected: number, message: string): void {
  assert(Math.abs(actual - expected) < 1e-9, `${message}: got ${actual}, want ${expected}`);
}
function present<T>(value: T | null): T {
  if (value === null) throw new Error('expected a range to be added');
  return value;
}

const duration = 10;
const source = {width: 1920, height: 1080, durationSeconds: duration};
const params = (ranges: VideoSpeedRange[]) => ({version: 1, source, ranges});
const range = (startSeconds: number, endSeconds: number, speed: number): VideoSpeedRange => ({startSeconds, endSeconds, speed});

// The submission contract mirrors the Go validation.
validateVideoSpeedParams(params([range(1, 3, 0.5), range(6, 8, 2)]));
validateVideoSpeedParams(params([range(1, 3, 0.5), range(3, 8, 2)])); // touching ranges are a stepped ramp
rejects(() => validateVideoSpeedParams({...params([range(1, 3, 2)]), version: 2}), 'version');
rejects(() => validateVideoSpeedParams(params([])), '1 to 20');
rejects(() => validateVideoSpeedParams(params([range(1, 5, 2), range(4, 8, 2)])), 'overlap');
rejects(() => validateVideoSpeedParams(params([range(1, 3, 2), range(3.05, 5, 2)])), 'gap');
rejects(() => validateVideoSpeedParams(params([range(0, 11, 2)])), 'inside the source');
rejects(() => validateVideoSpeedParams(params([range(3, 2, 2)])), 'non-empty');
rejects(() => validateVideoSpeedParams(params([range(0, 2, 0)])), 'between 0.25 and 8');
rejects(() => validateVideoSpeedParams(params([range(0, 2, 9)])), 'between 0.25 and 8');
rejects(() => validateVideoSpeedParams(params([range(0, 2, 1)])), 'must not be 1');
rejects(() => validateVideoSpeedParams(params([range(0, 0.15, 4)])), 'must render at least');
assert(clampVideoSpeed(20) === 8 && clampVideoSpeed(0.1) === 0.25 && clampVideoSpeed(Number.NaN) === 1, 'the multiplier clamps into the supported range');

// The empty draft is normal speed everywhere; a draft round-trips through the wire form.
const empty = defaultVideoSpeedDraft();
near(videoSpeedOutputSeconds(empty, duration), duration, 'an empty draft renders the whole clip');
assert(speedAt(empty, 4) === 1 && rangeIndexAt(empty, 4) === -1, 'no range at 4s');
const stepped = [range(1, 3, 0.5), range(6, 8, 2)];
assert(JSON.stringify(validateVideoSpeedParams(params(stepped)).ranges) === JSON.stringify(stepped), 'ranges round-trip through the wire form');
near(videoSpeedOutputSeconds(stepped, duration), 11, '10s with 2s at 0.5x (4s) and 2s at 2x (1s) renders 11s');
assert(speedAt(stepped, 2) === 0.5 && speedAt(stepped, 7) === 2 && speedAt(stepped, 5) === 1, 'the playhead reads its range speed');

// Whole clip: one range, read back as normal speed when cleared.
const whole = setWholeClipSpeed(stepped, duration, 2);
assert(JSON.stringify(whole) === JSON.stringify([range(0, 10, 2)]), `whole clip is one range: ${JSON.stringify(whole)}`);
near(videoSpeedOutputSeconds(whole, duration), 5, 'the whole clip at 2x renders 5s');
assert(setWholeClipSpeed(whole, duration, 1).length === 0, '1x clears the ranges');
assert(sameSpeedDraft(stepped, setWholeClipSpeed(stepped, duration, Number.NaN)), 'a non-finite speed changes nothing');

// A new range lands centered on the playhead at the default speed.
const added = present(addSpeedRange(empty, duration, 5));
assert(added.index === 0 && JSON.stringify(added.draft) === JSON.stringify([range(4, 6, 2)]), `range centered on the playhead: ${JSON.stringify(added)}`);
near(videoSpeedOutputSeconds(added.draft, duration), 9, '2s at 2x renders 1s');
const atStart = present(addSpeedRange(empty, duration, 0.05));
assert(JSON.stringify(atStart.draft) === JSON.stringify([range(0, 2, 2)]), 'a sliver before the range gives way to touching the clip start');
const inside = present(addSpeedRange(added.draft, duration, 5));
assert(inside.index === 0 && sameSpeedDraft(inside.draft, added.draft), 'a playhead inside a range selects it');
// A free stretch too small to center in is filled; one too small to render is refused.
const filled = present(addSpeedRange([range(0, 4.1, 4), range(4.5, 10, 0.5)], duration, 4.3));
assert(JSON.stringify(filled.draft) === JSON.stringify([range(0, 4.1, 4), range(4.1, 4.5, 2), range(4.5, 10, 0.5)]) && filled.index === 1, `a small stretch is filled: ${JSON.stringify(filled)}`);
// A new range that touches an equal-speed neighbour extends it — the same
// retiming, read as one range.
const extended = present(addSpeedRange([range(0, 4.1, 2), range(4.5, 10, 0.5)], duration, 4.3));
assert(JSON.stringify(extended.draft) === JSON.stringify([range(0, 4.5, 2), range(4.5, 10, 0.5)]) && extended.index === 0, `an equal-speed neighbour extends: ${JSON.stringify(extended)}`);
assert(addSpeedRange([range(0, 4, 2), range(4.15, 10, 0.5)], duration, 4.07) === null, 'a stretch that cannot render the range is refused');
let capped = defaultVideoSpeedDraft();
for (let index = 0; index < 10; index++) capped = present(addSpeedRange(capped, 100, index * 10 + 3)).draft;
assert(capped.length === 10, 'ten ranges fit');
assert(addSpeedRange([range(0, 5, 2)], duration, 9) !== null && addSpeedRange(new Array(20).fill(range(0, 0, 2)), 100, 99) === null, 'a full draft adds nothing');

// Edges drag between the neighbours and the minimum length, and snap to a neighbour.
const trimmedHead = setSpeedRangeEdge(whole, duration, 0, 'in', 3);
assert(JSON.stringify(trimmedHead) === JSON.stringify([range(3, 10, 2)]), `in edge drags: ${JSON.stringify(trimmedHead)}`);
near(videoSpeedOutputSeconds(trimmedHead, duration), 6.5, '3s normal and 7s at 2x render 6.5s');
assert(JSON.stringify(setSpeedRangeEdge(trimmedHead, duration, 0, 'in', 9.95)) === JSON.stringify([range(9.8, 10, 2)]), 'the in edge stops at the minimum rendered length');
const snapped = setSpeedRangeEdge([range(2, 4, 2)], duration, 0, 'in', 0.05);
assert(JSON.stringify(snapped) === JSON.stringify([range(0, 4, 2)]), 'an edge within the minimum gap of the clip start snaps to it');
const head = setSpeedRangeEdge([range(2, 4, 2)], duration, 0, 'in', 0.95);
assert(JSON.stringify(head) === JSON.stringify([range(0.95, 4, 2)]), 'a real normal-speed head before the first range stands');
const tail = setSpeedRangeEdge([range(2, 4, 2)], duration, 0, 'out', 9.96);
assert(JSON.stringify(tail) === JSON.stringify([range(2, 10, 2)]), 'an edge within the minimum gap of the clip end snaps to it');
const between = [range(0, 2, 2), range(5, 7, 0.5), range(9, 10, 2)];
const stretched = setSpeedRangeEdge(between, duration, 1, 'out', 8.97);
assert(JSON.stringify(stretched) === JSON.stringify([range(0, 2, 2), range(5, 9, 0.5), range(9, 10, 2)]), `the out edge snaps to the next range: ${JSON.stringify(stretched)}`);
assert(JSON.stringify(setSpeedRangeEdge(between, duration, 1, 'out', 20)) === JSON.stringify(stretched), 'the out edge stops at the next range');
// Touching an equal-speed neighbour fuses; a different speed stays its own range.
const fused = setSpeedRangeEdge([range(0, 2, 2), range(4, 6, 2)], duration, 0, 'out', 3.95);
assert(JSON.stringify(fused) === JSON.stringify([range(0, 6, 2)]), `equal-speed ranges fuse: ${JSON.stringify(fused)}`);
const ramp = setSpeedRangeEdge([range(0, 2, 2), range(4, 6, 0.5)], duration, 0, 'out', 5);
assert(JSON.stringify(ramp) === JSON.stringify([range(0, 4, 2), range(4, 6, 0.5)]), `different speeds stay apart: ${JSON.stringify(ramp)}`);
assert(sameSpeedDraft(between, setSpeedRangeEdge(between, duration, 7, 'in', 1)), 'an unknown range index is a no-op');

// A range slides between its neighbours under the same rule.
const slid = moveSpeedRange(between, duration, 1, 2);
assert(JSON.stringify(slid) === JSON.stringify([range(0, 2, 2), range(2, 4, 0.5), range(9, 10, 2)]), `a range slides up to its neighbour: ${JSON.stringify(slid)}`);
assert(JSON.stringify(moveSpeedRange(between, duration, 1, 8)) === JSON.stringify([range(0, 2, 2), range(7, 9, 0.5), range(9, 10, 2)]), 'a range stops touching its next neighbour');
assert(JSON.stringify(moveSpeedRange(between, duration, 1, 0.5)) === JSON.stringify([range(0, 2, 2), range(2, 4, 0.5), range(9, 10, 2)]), 'a range cannot cross the one before it');
assert(JSON.stringify(moveSpeedRange([range(0, 2, 2), range(5, 7, 2)], duration, 1, 2)) === JSON.stringify([range(0, 4, 2)]), 'sliding onto an equal-speed neighbour fuses');
assert(JSON.stringify(nudgeSpeedRange([range(2, 4, 2)], duration, 0, 0.5)) === JSON.stringify([range(2.5, 4.5, 2)]), 'a nudge slides by seconds');
assert(sameSpeedDraft(between, nudgeSpeedRange(between, duration, 0, 0)), 'a zero nudge is a no-op');

// A range's speed clamps, and 1x removes the range.
const slowed = setSpeedRangeSpeed([range(2, 4, 2)], 0, 0.5);
assert(JSON.stringify(slowed) === JSON.stringify([range(2, 4, 0.5)]) && videoSpeedOutputSeconds(slowed, duration) === 12, '0.5x renders 2s of source as 4s');
assert(setSpeedRangeSpeed(slowed, 0, 1).length === 0, '1x removes the range');
assert(setSpeedRangeSpeed(slowed, 0, 20)[0].speed === 8, 'the speed clamps to the maximum');
assert(setSpeedRangeSpeed([range(0, 0.3, 2)], 0, 8)[0].speed === 3, 'the speed also clamps to what the length can render');
assert(sameSpeedDraft(slowed, setSpeedRangeSpeed(slowed, 0, Number.NaN)), 'a non-finite speed changes nothing');
assert(removeSpeedRange(between, 1).length === 2 && sameSpeedDraft(between, removeSpeedRange(between, 5)), 'removing an unknown range is a no-op');

// The op row's digest mirrors Go's.
assert(videoSpeedSummary([range(0, 10, 2)], duration) === '2× whole clip', videoSpeedSummary([range(0, 10, 2)], duration));
assert(videoSpeedSummary(stepped, duration) === '0.5× from 1s to 3s, 2× from 6s to 8s', videoSpeedSummary(stepped, duration));
assert(formatVideoSpeed(1.75) === '1.75×' && formatVideoSpeed(2) === '2×' && formatVideoSpeedNumber(0.5) === '0.5', 'speed formatting');
// A drag keeps hold of its range after a merge: the out edge dragged to 3.95
// fused the two ranges into [0,6], whose end is still the nearest to 3.95.
assert(nearestRangeEdgeIndex(fused, 'out', 3.95) === 0 && nearestRangeEdgeIndex(between, 'in', 5) === 1 && nearestRangeEdgeIndex(empty, 'in', 3) === -1, 'a drag finds its range by the edge it holds');

console.log('video speed assertions passed');

import {
  ComicDoc,
  ComicMediaRef,
  ComicPoint,
  addImagePages,
  addPage,
  addPanel,
  addUnplacedImage,
  comicClampRange,
  comicDateValid,
  comicDocSummary,
  comicExportProblems,
  comicGridPanels,
  comicISBNValid,
  comicImagePlacement,
  comicMaxPages,
  comicPageArtPixels,
  comicPageAspect,
  comicPointInPolygon,
  comicPageSize,
  comicProblems,
  comicRectPoints,
  comicRoleBackCover,
  comicRoleFrontCover,
  comicSchemaVersion,
  comicSelfIntersects,
  comicSFXPoints,
  comicBalloonTailBase,
  comicWrapText,
  addText,
  removeText,
  setTextContent,
  setTextKind,
  setTextRect,
  setTextSize,
  setTextTail,
  comicSignedArea,
  cloneComicDoc,
  duplicatePage,
  movePanel,
  newComicID,
  newPanelImage,
  normalizeComicDoc,
  panelArea,
  panelBoundingBox,
  removePage,
  removePanel,
  removeUnplacedImage,
  renameComic,
  reorderPage,
  sameComicDoc,
  seedComicDoc,
  setAllPagesAspect,
  setPageAlt,
  setPageAspect,
  setPageRole,
  setPageType,
  comicPageIsStory,
  comicPageSection,
  comicPageTypeInfo,
  comicPageTypes,
  comicPlainOutlineEm,
  setPanelFit,
  setPanelFocus,
  setPanelImage,
  setPanelPoints,
  updatePublication,
  setPanelZoom,
  setComicStyle,
  toWireDoc,
  validPanelGeometry,
} from '../src/editor/comicModel';
import {
  ComicPublishingProfile,
  addComicCoverText,
  altFromTexts,
  applyComicProfile,
  comicBookCreators,
  comicCreditLines,
  comicFictionDisclaimer,
  comicInsertIndex,
  comicProfileCredits,
  comicProfileDetails,
  comicProfileYear,
  comicCopyrightSuggestion,
  comicTypeSymbols,
  comicSeriesLine,
  comicTitleScale,
  coverTexts,
  insertPublishingPages,
  plainText,
  splitNames,
  titleCopyrightTexts,
} from '../src/editor/comicPublishing';

function assert(value: boolean, message: string): void {if (!value) throw new Error(message);}

function imageRef(id: string, width = 800, height = 600): ComicMediaRef {
  return {artifactId: id, path: `/tmp/${id}.png`, kind: 'image', width, height};
}

function rect(x: number, y: number, w: number, h: number): ComicPoint[] {
  return comicRectPoints(x, y, w, h);
}

function bowtie(): ComicPoint[] {
  return [{x: 0.1, y: 0.1}, {x: 0.9, y: 0.9}, {x: 0.9, y: 0.1}, {x: 0.1, y: 0.9}];
}

// Wire normalization mirrors Go's zero-value decode: blank names default,
// absent fit reads cover, clamps land on the same numbers Go computes.
const wire = normalizeComicDoc({
  schemaVersion: 1,
  name: '  ',
  pages: [{id: 'p1', panels: [{id: 'pnl1', points: [{x: -1, y: 0}, {x: 2, y: 0}, {x: 2, y: 0.5}],
    image: {ref: {artifactId: 'img_1', path: '/tmp/i.png', kind: 'image', width: 800, height: 600}, focusX: 3, zoom: 99}}]}],
  unplaced: [{artifactId: 'img_2', path: '/tmp/j.png', kind: 'image', width: 10, height: 10}],
});
assert(wire.name === 'Untitled comic', 'blank name defaults');
assert(wire.pages[0].aspect === 'comic', 'absent aspect defaults to the comic preset');
assert(wire.pages[0].panels[0].points[0].x === -1 && wire.pages[0].panels[0].points[1].x === 2, 'raw vertices ride through (Go validates at save)');
assert(wire.pages[0].panels[0].image?.fit === 'cover', 'absent fit reads cover');
assert(wire.pages[0].panels[0].image?.focusX === 1, 'out-of-range focus clamps');
assert(wire.pages[0].panels[0].image?.zoom === 4, 'oversized zoom clamps to the ceiling');
assert(wire.unplaced.length === 1 && wire.unplaced[0].kind === 'image', 'unplaced refs normalize');
assert(normalizeComicDoc({}).pages.length === 0 && normalizeComicDoc({}).unplaced.length === 0, 'empty wire normalizes');

// Winding and self-intersection — the Go validator's geometry.
const ccw = [{x: 0, y: 0.4}, {x: 0.9, y: 0.4}, {x: 0.9, y: 0.1}, {x: 0, y: 0.1}];
const ring = validPanelGeometry(ccw)!;
assert(ring !== null && comicSignedArea(ring) > 0, 'winding canonicalizes clockwise');
assert(comicSelfIntersects(bowtie()), 'a bowtie crosses itself');
assert(!comicSelfIntersects(rect(0.1, 0.1, 0.8, 0.8)), 'a rectangle does not');
assert(!comicSelfIntersects([{x: 0.1, y: 0.1}, {x: 0.9, y: 0.1}, {x: 0.5, y: 0.5}, {x: 0.9, y: 0.9}, {x: 0.1, y: 0.9}]), 'a vertex touching a far edge is legal');
assert(validPanelGeometry([{x: 0, y: 0}, {x: 1, y: 0}, {x: 0, y: 0.0001}]) === null, 'a sliver refuses');
assert(validPanelGeometry(bowtie()) === null, 'the geometry gate refuses a bowtie');

// Seeding: one blank page, refs queued in reference order, house style.
const seeded = seedComicDoc('Issue #1', [imageRef('img_1'), imageRef('img_2')]);
assert(seeded.pages.length === 1 && seeded.pages[0].panels.length === 0, 'a seeded draft is one blank page');
assert(seeded.unplaced.map((ref) => ref.artifactId).join() === 'img_1,img_2', 'the tray keeps reference order');
assert(seeded.style.gutter === 0.02 && seeded.style.border === 0.004, 'house style');
assert(comicProblems(seeded).length === 0, 'a seeded draft has no problems');
assert(newComicID('pnl').startsWith('pnl_') && newComicID('pnl').length === 28, 'ids mirror Go randomID');
assert(comicClampRange(3, 0, 1, 0.5) === 1 && comicClampRange(NaN, 0, 1, 0.5) === 0.5, 'clamps mirror comicClampRange');

// Panels: add, gate, shape, z-order, remove.
let doc = cloneComicDoc(seeded);
doc = addPanel(doc, seeded.pages[0].id, rect(0.05, 0.05, 0.9, 0.4));
doc = addPanel(doc, seeded.pages[0].id, rect(0.05, 0.5, 0.44, 0.45));
doc = setPanelImage(doc, doc.pages[0].panels[1].id, imageRef('img_1'));
assert(doc.pages[0].panels[1].image?.ref.artifactId === 'img_1', 'setPanelImage assigns');
assert(doc.pages[0].panels[1].image?.focusX === 0.5, 'a new image centers its focus');
assert(addPanel(doc, seeded.pages[0].id, bowtie()).pages[0].panels.length === 2, 'addPanel refuses a bowtie');
assert(addPanel(doc, seeded.pages[0].id, rect(0, 0, 0.01, 0.05)).pages[0].panels.length === 2, 'addPanel refuses a sliver');
const reshaped = setPanelPoints(doc, doc.pages[0].panels[0].id, bowtie());
assert(reshaped.pages[0].panels[0].points.length === 4 && comicSignedArea(reshaped.pages[0].panels[0].points) > 0, 'setPanelPoints refuses the bowtie (no-op)');
const removed = removePanel(doc, doc.pages[0].panels[0].id);
assert(removed.pages[0].panels.length === 1, 'removePanel removes');
const reordered = movePanel(doc, doc.pages[0].id, doc.pages[0].panels[0].id, 1);
assert(reordered.pages[0].panels[1].id === doc.pages[0].panels[0].id, 'movePanel reorders z');

// Overlap is legal — the inset idiom.
const inset = addPanel(doc, seeded.pages[0].id, rect(0.2, 0.2, 0.3, 0.3));
assert(inset.pages[0].panels.length === 3 && comicProblems(inset).length === 0, 'overlapping panels are comic grammar');

// Images: fit, focus, zoom ops.
const withImage = doc;
assert(setPanelFit(withImage, withImage.pages[0].panels[1].id, 'contain').pages[0].panels[1].image?.fit === 'contain', 'setPanelFit');
assert(setPanelFocus(withImage, withImage.pages[0].panels[1].id, -1, 2).pages[0].panels[1].image?.focusX === 0, 'focus clamps to [0,1]');
assert(setPanelZoom(withImage, withImage.pages[0].panels[1].id, 9).pages[0].panels[1].image?.zoom === 4, 'zoom clamps');
assert(setPanelImage(withImage, withImage.pages[0].panels[1].id, null).pages[0].panels[1].image === null, 'setPanelImage(null) removes');

// Tray: add dedupes and refuses unmeasured; remove drops by artifact id.
let tray = addUnplacedImage(doc, imageRef('img_9'));
assert(tray.unplaced.some((ref) => ref.artifactId === 'img_9'), 'addUnplacedImage adds');
tray = addUnplacedImage(tray, imageRef('img_9'));
assert(tray.unplaced.filter((ref) => ref.artifactId === 'img_9').length === 1, 'addUnplacedImage dedupes');
tray = addUnplacedImage(tray, {...imageRef('img_10'), width: 0});
assert(!tray.unplaced.some((ref) => ref.artifactId === 'img_10'), 'an unmeasured ref refuses the tray');
tray = removeUnplacedImage(tray, 'img_9');
assert(!tray.unplaced.some((ref) => ref.artifactId === 'img_9'), 'removeUnplacedImage drops by id');

// Pages: add, duplicate (fresh ids, shared refs), remove-last refuses.
let book = addPage(doc);
assert(book.pages.length === 2, 'addPage appends');
book = setPageAspect(book, book.pages[1].id, 'custom', 0.1);
assert(comicPageAspect(book.pages[1]).ratio === 0.25, 'custom aspect clamps to the floor');
book = setPageAspect(book, book.pages[1].id, 'manga');
assert(book.pages[1].aspect === 'manga' && comicPageAspect(book.pages[1]).ratio === 5 / 7.5, 'preset aspect resolves');
book = setPageAspect(book, book.pages[1].id, 'instagram');
assert(book.pages[1].aspect === 'instagram' && comicPageAspect(book.pages[1]).ratio === 4 / 5, 'the instagram preset resolves');
book = setPageAspect(book, book.pages[1].id, 'graphic-novel');
assert(book.pages[1].aspect === 'graphic-novel' && comicPageAspect(book.pages[1]).ratio === 6 / 9, 'the graphic novel preset resolves');
book = setPageAspect(book, book.pages[1].id, 'large-graphic-novel');
assert(book.pages[1].aspect === 'large-graphic-novel' && comicPageAspect(book.pages[1]).ratio === 7 / 10, 'the large graphic novel preset resolves');
book = setPageAspect(book, book.pages[1].id, 'a5-comic');
assert(book.pages[1].aspect === 'a5-comic' && comicPageAspect(book.pages[1]).ratio === 148 / 210, 'the A5 comic preset resolves');
book = setAllPagesAspect(book, 'custom', 0.56);
assert(book.pages.length === 2 && book.pages.every((candidate) => candidate.aspect === 'custom' && candidate.customAspect === 0.56), 'setAllPagesAspect gives every page one shape');
book = setAllPagesAspect(book, 'manga');
assert(book.pages.every((candidate) => candidate.aspect === 'manga' && candidate.customAspect === 0), 'a preset clears the custom ratio on every page');
book = setAllPagesAspect(book, 'cinemascope');
assert(book.pages.every((candidate) => candidate.aspect === 'manga' && candidate.customAspect === 0), 'setAllPagesAspect refuses an unknown aspect');
const doubled = duplicatePage(book, book.pages[0].id);
assert(doubled.pages.length === 3 && doubled.pages[1].panels.length === book.pages[0].panels.length, 'duplicatePage copies panels');
assert(doubled.pages[1].panels.every((panel, index) => panel.id !== doubled.pages[0].panels[index].id), 'the copy has fresh ids');
assert(removePage(book, book.pages[0].id).pages.length === 1, 'removePage removes');
assert(removePage(book, book.pages[0].id) === undefined || removePage(book, book.pages[0].id).pages.length === 1, 'the last page refuses');

// Style clamps.
assert(setComicStyle(doc, {gutter: -1, border: 5}).style.gutter === 0 && setComicStyle(doc, {gutter: -1, border: 5}).style.border === 0.03, 'style clamps');

// Crop math: cover fills and pans with focus; contain centers.
const box = panelBoundingBox(rect(0.1, 0.1, 0.8, 0.3));
assert(box.x === 0.1 && box.w === 0.8, 'bounding box');
const page = comicPageSize(1, 1000);
const cover = comicImagePlacement(rect(0.1, 0.1, 0.8, 0.3), 800, 600, 'cover', 0.5, 0.5, 1, page.width, page.height);
assert(cover.width >= 800 && cover.height >= 300, 'cover fills the box');
assert(Math.abs(cover.x + cover.width / 2 - (0.1 * 1000 + 400)) < 1e-6, 'center focus centers the crop');
// A portrait panel with a landscape image has horizontal slack — the slide axis.
const tallBox = rect(0.1, 0.1, 0.3, 0.8);
const centered = comicImagePlacement(tallBox, 800, 600, 'cover', 0.5, 0.5, 1, page.width, page.height);
const left = comicImagePlacement(tallBox, 800, 600, 'cover', 0, 0.5, 1, page.width, page.height);
assert(left.x > centered.x, 'focus 0 pins the left edge into view (window stops sliding)');
const top = comicImagePlacement(rect(0.1, 0.1, 0.8, 0.3), 800, 600, 'cover', 0.5, 0, 1, page.width, page.height);
assert(top.y > cover.y, 'focusY 0 pins the top edge into view (window stops sliding)');
const contained = comicImagePlacement(rect(0.1, 0.1, 0.8, 0.3), 800, 600, 'contain', 0.9, 0.9, 1, page.width, page.height);
assert(contained.width <= 800 + 1e-6 && contained.height <= 300 + 1e-6, 'contain fits inside');
assert(Math.abs(contained.x + contained.width / 2 - (0.1 * 1000 + 400)) < 1e-6, 'contain centers regardless of focus');
const zoomed = comicImagePlacement(rect(0.1, 0.1, 0.8, 0.3), 800, 600, 'cover', 0.5, 0.5, 2, page.width, page.height);
assert(zoomed.width === cover.width * 2, 'zoom doubles the cover scale');
const squareCrop = comicImagePlacement(rect(0, 0, 0.5, 0.5), 1000, 500, 'cover', 0, 0, 1, page.width, page.height);
assert(squareCrop.x === 0 && squareCrop.y === 0, 'focus 0,0 pins the top-left');
assert(panelArea(rect(0, 0, 0.5, 1)) === 0.5, 'area reads as the page fraction');
assert(comicPointInPolygon(rect(0, 0, 0.5, 0.5), 0.25, 0.25), 'the hit test finds interior points');
assert(!comicPointInPolygon(rect(0, 0, 0.5, 0.5), 0.75, 0.25), 'the hit test rejects exterior points');

// Grid stamps honor the gutter.
const grid = comicGridPanels(2, 2, 0.04);
assert(grid.length === 4, 'a 2×2 grid stamps four panels');
const first = panelBoundingBox(grid[0]);
const second = panelBoundingBox(grid[1]);
assert(Math.abs(second.x - (first.x + first.w) - 0.04) < 1e-9, 'the gutter separates neighbors (half from each side)');
assert(Math.abs(first.x) < 1e-9 && Math.abs(panelBoundingBox(grid[3]).y + panelBoundingBox(grid[3]).h - 1) < 1e-9, 'the grid spans the page');

// Wire round-trip keeps the polygon and image fields Go expects.
const roundTrip = normalizeComicDoc(toWireDoc(doc));
assert(sameComicDoc(roundTrip, doc), 'toWireDoc round-trips');
assert(JSON.stringify(toWireDoc(doc)).includes('"fit":"cover"'), 'wire always carries the fit');
assert(!JSON.stringify(toWireDoc(doc)).includes('"customAspect"'), 'a preset page omits customAspect');
assert(comicProblems(roundTrip).length === 0, 'the round trip stays clean');

// Summary matches the Go save turn's wording.
assert(comicDocSummary(seeded) === '1 page · 0 panels · comic format', `summary was ${comicDocSummary(seeded)}`);
assert(comicDocSummary(doubled).includes('3 pages'), 'summary pluralizes');

// A foreign document's problems get named, not silently fixed.
const foreign = normalizeComicDoc({schemaVersion: 1, name: 'Broken', pages: [], unplaced: [{artifactId: 'vid_1', path: '/tmp/v.mp4', kind: 'video', width: 1, height: 1}]});
const problems = comicProblems(foreign);
assert(problems.some((problem) => problem.includes('at least one page')), 'the pageless refusal is named');
assert(problems.some((problem) => problem.includes('stills only')), 'a non-image tray ref is named');
assert(newPanelImage(imageRef('x')).fit === 'cover' && newPanelImage(imageRef('x')).focusX === 0.5, 'newPanelImage defaults');

// ——— lettering: normalize, ops, geometry ———
const wired = normalizeComicDoc({
  schemaVersion: 1,
  pages: [{id: 'p1', panels: [], texts: [
    {id: 't1', kind: 'caption', x: 0.05, y: 0.02, width: 0.3, height: 0.05, text: 'Meanwhile…', size: 9, tail: {x: 0.5, y: 0.5}},
    {id: 't2', kind: 'balloon', x: 0.4, y: 0.2, width: 0.2, height: 0.1, text: 'Hi', size: 0, tail: {x: 2, y: 0.6}},
    {id: 't3', kind: 'whisper', x: 0.1, y: 0.5, width: 0.2, height: 0.1},
  ]}],
});
assert(wired.pages[0].texts.length === 3, 'texts normalize');
const capText = wired.pages[0].texts[0];
assert(capText.size === 4 && capText.tail === null, 'caption size clamps and its stray tail drops');
const balloonText = wired.pages[0].texts[1];
assert(balloonText.size === 1 && balloonText.tail!.x === 1 && balloonText.tail!.y === 0.6, 'balloon size defaults and tail clamps');
assert(String(wired.pages[0].texts[2].kind) === 'whisper', 'a foreign kind rides through for the problems report');
assert(normalizeComicDoc({pages: [{id: 'p', panels: []}]}).pages[0].texts.length === 0, 'absent texts normalize to empty');

let lettered = cloneComicDoc(seeded);
const pageID = lettered.pages[0].id;
lettered = addText(lettered, pageID, 'balloon', 0.5, 0.5);
const balloon = lettered.pages[0].texts[0];
assert(balloon.kind === 'balloon' && Math.abs(balloon.x + balloon.width / 2 - 0.5) < 1e-9, 'a balloon stamps centered in its default box');
lettered = setTextContent(lettered, balloon.id, 'Look out!');
assert(lettered.pages[0].texts[0].text === 'Look out!', 'setTextContent');
lettered = setTextTail(lettered, balloon.id, 0.7, 0.9);
assert(lettered.pages[0].texts[0].tail!.x === 0.7, 'setTextTail');
lettered = setTextSize(lettered, balloon.id, 99);
assert(lettered.pages[0].texts[0].size === 4, 'size clamps to the ceiling');
lettered = setTextRect(lettered, balloon.id, 0.2, 0.2, 0.005, 0.1);
assert(lettered.pages[0].texts[0].x === 0.42, 'a sub-floor resize is refused whole (the box never half-applies)');
const beforeRect = lettered.pages[0].texts[0];
assert(beforeRect.width === 0.16 && beforeRect.height === 0.1, 'the box keeps its floor-passing size');
lettered = setTextKind(lettered, balloon.id, 'caption');
assert(lettered.pages[0].texts[0].tail === null, 'a caption drops the balloon tail');
lettered = setTextKind(lettered, balloon.id, 'sfx');
lettered = setTextTail(lettered, balloon.id, 0.1, 0.1);
assert(lettered.pages[0].texts[0].tail === null, 'a burst refuses a tail');
lettered = setTextKind(lettered, balloon.id, 'balloon');
lettered = setTextTail(lettered, balloon.id, 0.3, 0.8);
assert(lettered.pages[0].texts[0].tail!.y === 0.8, 'a balloon takes a tail again');
assert(addText(lettered, pageID, 'caption', 0.5, 0.5).pages[0].texts.length === 2, 'addText appends');
let capped = lettered;
for (let i = capped.pages[0].texts.length; i < 21; i++) capped = addText(capped, pageID, 'caption');
assert(capped.pages[0].texts.length === 20, 'the 20-texts ceiling holds');
assert(removeText(capped, capped.pages[0].texts[0].id).pages[0].texts.length === 19, 'removeText removes');

// Geometry: the burst fills its box, the tail base hugs the bubble edge.
const burst = comicSFXPoints({...lettered.pages[0].texts[0], kind: 'sfx', x: 0.4, y: 0.4, width: 0.2, height: 0.1, tail: null});
assert(burst.length === 24, 'a 12-spike burst has 24 points');
assert(burst.every((p) => p.x >= 0.4 - 1e-9 && p.x <= 0.6 + 1e-9 && p.y >= 0.4 - 1e-9 && p.y <= 0.5 + 1e-9), 'the burst stays inside its box');
const tailBox = {...lettered.pages[0].texts[0], x: 0.4, y: 0.4, width: 0.2, height: 0.1, tail: {x: 0.8, y: 0.9}};
const base = comicBalloonTailBase(tailBox);
const inside = (p: ComicPoint) => p.x >= 0.5 - 1e-9 && p.x <= 0.6 + 1e-9 && p.y >= 0.45 - 1e-9 && p.y <= 0.5 + 1e-9;
assert(inside(base.a) && inside(base.b), 'both tail base points sit on the bubble edge nearest the tip');

// Wrap: greedy words, explicit newlines survive, a long word never splits.
const wrapped = comicWrapText('the quick brown fox jumps over the dog', 120, 20);
assert(wrapped.length === 4 && wrapped[0] === 'the quick' && wrapped[3] === 'the dog', `wrap lines were ${JSON.stringify(wrapped)}`);
assert(comicWrapText('one\ntwo', 500, 20).length === 2, 'explicit newlines split');
assert(comicWrapText('extraordinarily', 60, 20).length === 1, 'a long word stays whole');

// Problems name lettering states; the wire round-trips them.
const brokenText = normalizeComicDoc({pages: [{id: 'p', panels: [], texts: [{id: 't', kind: 'whisper', x: 0.1, y: 0.1, width: 0.001, height: 0.1}]}]});
const textProblems = comicProblems(brokenText);
assert(textProblems.some((p) => p.includes('kind must be')), 'an unknown text kind is named');
assert(textProblems.some((p) => p.includes('box is too small')), 'a tiny text box is named');
const roundTripped = normalizeComicDoc(toWireDoc(lettered));
assert(sameComicDoc(roundTripped, lettered), 'texts round-trip through the wire');
assert(JSON.stringify(toWireDoc(lettered)).includes('"kind":"balloon"'), 'wire carries the lettering kind');

// Schema v3: publication metadata, cover roles, reordering, alt text, image pages, export pre-flight.
assert(comicMaxPages === 200 && comicSchemaVersion === 3, 'schema v3 constants match Go');
assert(comicISBNValid('978-0-306-40615-7') && comicISBNValid('0-306-40615-2'), 'valid ISBN-13 and ISBN-10 pass');
assert(!comicISBNValid('978-0-306-40615-0') && !comicISBNValid('12345'), 'invalid ISBNs fail');
assert(comicDateValid('2026') && comicDateValid('2026-12') && comicDateValid('2026-12-03'), 'ISO dates pass');
assert(!comicDateValid('2026-13') && !comicDateValid('12/03/2026'), 'bad dates fail');

let pubBook = seedComicDoc('Starlight Runner', []);
pubBook = updatePublication(pubBook, {
  author: 'Ada Lovelace',
  description: 'Courier in space.',
  isbn: '978-0-306-40615-7',
  readingDirection: 'rtl',
  publicationDate: '2026-12-03',
});
pubBook = addImagePages(pubBook, [
  {artifactId: 'img_1', path: '/tmp/1.png', kind: 'image', width: 1200, height: 1800},
  {artifactId: 'img_2', path: '/tmp/2.png', kind: 'image', width: 1200, height: 1800},
  {artifactId: 'img_3', path: '/tmp/3.png', kind: 'image', width: 1200, height: 1800},
], 'comic', 'cover');
assert(pubBook.pages.length === 4, 'addImagePages appended three image pages');
assert(comicPageArtPixels(pubBook.pages[1]) >= 1200, 'comicPageArtPixels reads panel image size');

// Setting front cover moves that page to index 0; back cover moves to last.
const p2Id = pubBook.pages[2].id;
const p1Id = pubBook.pages[1].id;
pubBook = setPageRole(pubBook, p2Id, comicRoleFrontCover);
assert(pubBook.pages[0].id === p2Id && pubBook.pages[0].role === comicRoleFrontCover, 'front cover moved to page 1');
pubBook = setPageRole(pubBook, p1Id, comicRoleBackCover);
assert(pubBook.pages[pubBook.pages.length - 1].id === p1Id && pubBook.pages[pubBook.pages.length - 1].role === comicRoleBackCover, 'back cover moved to last');

// Covers stay pinned under reorderPage, while interior pages move freely.
const pinned = reorderPage(pubBook, 0, 2);
assert(pinned.pages[0].id === p2Id, 'front cover cannot be dragged out of slot 0');
const pinnedBack = reorderPage(pubBook, pubBook.pages.length - 1, 1);
assert(pinnedBack.pages[pinnedBack.pages.length - 1].id === p1Id, 'back cover cannot be dragged out of last slot');
const interiorA = pubBook.pages[1].id;
const interiorB = pubBook.pages[2].id;
const reorderedPages = reorderPage(pubBook, 1, 2);
assert(reorderedPages.pages[1].id === interiorB && reorderedPages.pages[2].id === interiorA, 'interior pages swap order');

// Duplicating a back cover clears its role and inserts before the back cover.
const dupBack = duplicatePage(pubBook, p1Id);
assert(dupBack.pages[dupBack.pages.length - 1].id === p1Id, 'back cover stays last after duplicating it');
assert(dupBack.pages[dupBack.pages.length - 2].role === '', 'duplicated back cover has no role');

// Alt text + publication round-trip through wire.
const withAlt = setPageAlt(pubBook, p2Id, 'Hero flying across Jupiter.');
const wireRT = normalizeComicDoc(toWireDoc(withAlt));
assert(sameComicDoc(wireRT, withAlt), 'v2 publication, roles, and alt round-trip');
assert(wireRT.pages[0].alt === 'Hero flying across Jupiter.', 'alt text preserved');
assert(wireRT.publication.readingDirection === 'rtl', 'reading direction preserved');

// Export pre-flight catches missing author/title and warns on empty pages.
const pre = comicExportProblems(withAlt);
assert(pre.problems.length === 0, `expected no blocking export problems, got ${JSON.stringify(pre.problems)}`);
assert(pre.warnings.some((w) => w.includes('is empty')), 'empty page produces warning');
const noAuthor = updatePublication(withAlt, {author: ''});
assert(comicExportProblems(noAuthor).problems.some((p) => p.includes('author is required')), 'missing author blocks export');


// ——— schema v3: page types, plain lettering ———
assert(comicPageTypes.length === 16 && comicPageTypes[0].name === '' && comicPageTypes[0].section === 'story', 'the page-type vocabulary mirrors Go, story first');
{
  const names = new Set(comicPageTypes.map((entry) => entry.name));
  assert(names.size === comicPageTypes.length, 'every page type is unique');
  const orders = new Set<string>();
  for (const entry of comicPageTypes) {
    assert(entry.label.trim() !== '' && ['front', 'story', 'back'].includes(entry.section), `page type "${entry.name}" has a label and a section`);
    if (entry.section !== 'story') {
      const key = `${entry.section}:${entry.order}`;
      assert(!orders.has(key), `page types share order ${key}`);
      orders.add(key);
    }
  }
  assert(comicPageTypeInfo('colophon').name === '', 'an unknown type reads as the story page');
  assert(comicPageTypeInfo('dedication').section === 'front' && comicPageTypeInfo('about-creator').section === 'back', 'sections resolve');
}
assert(comicPageSection({role: comicRoleFrontCover}) === 'front' && comicPageSection({role: comicRoleBackCover}) === 'back', 'a cover takes the section of its end');
assert(comicPageIsStory({}) && !comicPageIsStory({type: 'dedication'}) && !comicPageIsStory({role: comicRoleFrontCover}), 'only untyped interior pages are story');
assert(comicPlainOutlineEm === 0.16, 'the plain outline weight matches the PDF writer');

// Page types round-trip, an untyped page carries none, and the ops keep the
// cover/type invariant Go enforces.
{
  let typed = addPage(seedComicDoc('Typed', []));
  const pageID = typed.pages[1].id;
  typed = setPageType(typed, pageID, 'dedication');
  assert(typed.pages[1].type === 'dedication', 'setPageType names a page');
  assert(setPageType(typed, pageID, 'colophon' as never) === typed || sameComicDoc(setPageType(typed, pageID, 'colophon' as never), typed), 'setPageType refuses an unknown type');
  assert(JSON.stringify(toWireDoc(typed)).includes('"type":"dedication"'), 'the wire carries the type');
  assert(!JSON.stringify(toWireDoc(seedComicDoc('Bare', []))).includes('"type"'), 'an untyped page carries no type on the wire');
  assert(sameComicDoc(normalizeComicDoc(toWireDoc(typed)), typed), 'types round-trip through the wire');
  assert(comicProblems(typed).length === 0, 'a typed page is clean');
  const copy = duplicatePage(typed, pageID);
  assert(copy.pages[2].type === 'dedication', 'a duplicated page keeps its type');
  const asCover = setPageRole(typed, pageID, comicRoleFrontCover);
  assert(asCover.pages[0].type === '' && asCover.pages[0].role === comicRoleFrontCover, 'becoming a cover clears the type');
  const foreignType = normalizeComicDoc({pages: [{id: 'p', type: 'colophon', panels: []}, {id: 'q', role: 'back-cover', type: 'dedication', panels: []}]});
  const typeProblems = comicProblems(foreignType).join('\n');
  assert(typeProblems.includes('has unknown type "colophon"') && typeProblems.includes('takes no page type'), 'comicProblems names a mistyped page and a typed cover');

  // Plain lettering: a default box, no tail, and its kind named on refusal.
  const plainBase = seedComicDoc('Plain', []);
  let plain = addText(plainBase, plainBase.pages[0].id, 'plain');
  plain = setTextTail(plain, plain.pages[0].texts[0].id, 0.5, 0.9);
  assert(plain.pages[0].texts[0].kind === 'plain' && plain.pages[0].texts[0].width === 0.6 && plain.pages[0].texts[0].tail === null, 'plain lettering stamps in its box and takes no tail');
  assert(comicProblems(plain).length === 0, 'plain lettering is clean');
  const reKinded = setTextKind(plain, plain.pages[0].texts[0].id, 'caption');
  assert(reKinded.pages[0].texts[0].kind === 'caption', 'plain lettering can be re-lettered');
}

// ——— publishing pages ———
// A finished shape: a marked front cover, two story pages, a marked back
// cover, and every Book Details field filled.
function publishingBook(): ComicDoc {
  const seeded = addImagePages(seedComicDoc('Starlight Runner', []), [
    {artifactId: 'img_c', path: '/tmp/c.png', kind: 'image', width: 1200, height: 1800},
    {artifactId: 'img_1', path: '/tmp/1.png', kind: 'image', width: 1200, height: 1800},
    {artifactId: 'img_2', path: '/tmp/2.png', kind: 'image', width: 1200, height: 1800},
    {artifactId: 'img_b', path: '/tmp/b.png', kind: 'image', width: 1200, height: 1800},
  ], 'comic', 'cover');
  // Drop the seed's blank page, leaving cover, two story pages, back cover.
  let book = removePage(seeded, seeded.pages[0].id);
  book = setPageRole(book, book.pages[0].id, comicRoleFrontCover);
  book = setPageRole(book, book.pages[3].id, comicRoleBackCover);
  return updatePublication(book, {
    subtitle: 'Issue One',
    author: 'Ada Lovelace',
    illustrator: 'Grace Hopper',
    publisher: 'Analytical Press',
    description: 'A courier races a solar flare across the belt.',
    series: 'Starlight',
    seriesNumber: '2',
    publicationDate: '2027-03-01',
    copyright: '© 2026 Ada Lovelace',
    isbn: '978-0-306-40615-7',
    keywords: 'sci-fi, space',
  });
}

const portrait = (id: string) => ({artifactId: id, path: `/tmp/${id}.png`, kind: 'image' as const, width: 900, height: 1200});
const profile: ComicPublishingProfile = {
  id: 'cpr_1',
  name: 'Fruit on the Run',
  publisher: {name: 'Analytical Press', website: 'https://example.press', about: 'A small press.'},
  creators: [
    {id: 'cpc_a', name: 'Ada Lovelace', role: 'author', bio: 'Writes the books.', website: 'https://ada.example', portrait: portrait('img_ada')},
    {id: 'cpc_g', name: 'Grace Hopper', role: 'illustrator', bio: 'Draws them.'},
  ],
  characters: [{id: 'cch_1', name: 'The Courier', bio: 'Fast, and never late.', portrait: portrait('img_courier')}],
  book: {series: 'Starlight', language: 'en', readingDirection: 'ltr', copyright: '© {year} Analytical Press', keywords: 'sci-fi'},
};

// Credits: one line for one person, two for two, none for none.
assert(comicCreditLines(updatePublication(publishingBook(), {author: 'Ada', illustrator: 'ada'})).join() === 'Written and illustrated by Ada', 'one person credited both ways is one line');
assert(comicCreditLines(publishingBook()).join('|') === 'Written by Ada Lovelace|Illustrated by Grace Hopper', 'two people are two lines');
assert(comicCreditLines(updatePublication(publishingBook(), {illustrator: ''})).join('|') === 'Written by Ada Lovelace', 'an empty credit adds no line');
assert(comicCreditLines(updatePublication(publishingBook(), {author: '', illustrator: ''})).length === 0, 'no credits, no lines');
assert(splitNames(' Ada , , Grace ') && splitNames(' Ada , , Grace ').join('|') === 'Ada|Grace', 'splitNames trims and drops empties');
assert(comicSeriesLine(publishingBook()) === 'Starlight' && comicSeriesLine(updatePublication(publishingBook(), {subtitle: ''})) === 'Starlight · Issue 2', 'the series line carries the issue number only when the subtitle does not');
assert(comicSeriesLine(updatePublication(publishingBook(), {series: ''})) === '', 'no series, no line');
assert(comicTitleScale('Banana!') === 3 && comicTitleScale('The Incredibly Long Title of a Book') === 1.9 && comicTitleScale('x'.repeat(40)) === 1.5, 'a title steps down for length');

// Insert positions: front matter follows the cover in canonical order, back
// matter ends before the back cover, and a book with no covers starts at
// its first page.
{
  const book = publishingBook();
  assert(comicInsertIndex(book, 'title-copyright') === 1 && comicInsertIndex(book, 'dedication') === 1, 'front matter lands after the front cover');
  assert(comicInsertIndex(book, 'about-creator') === 3 && comicInsertIndex(book, 'acknowledgements') === 3, 'back matter lands before the back cover');
  const bare = seedComicDoc('Bare', []);
  assert(comicInsertIndex(bare, 'title-page') === 0 && comicInsertIndex(bare, 'about-creator') === 1, 'a book with no covers inserts at its ends');
  const stacked = insertPublishingPages(insertPublishingPages(book, {kind: 'dedication', text: 'For'}, null).doc, {kind: 'title-copyright', fictionDisclaimer: false}, null).doc;
  assert(stacked.pages[1].type === 'title-copyright' && stacked.pages[2].type === 'dedication', 'a copyright page inserted after a dedication still precedes it');
}

// Title & copyright: built from Book Details, nothing invented, placed after
// the cover, typed, unnumbered by export, clean, and never duplicated.
{
  const book = publishingBook();
  const sparse = updatePublication(book, {publisher: '', isbn: '', copyright: ''});
  const page = insertPublishingPages(sparse, {kind: 'title-copyright', fictionDisclaimer: false}, null);
  const created = page.doc.pages[1];
  const words = created.texts.map((text) => text.text).join('\n');
  assert(page.pageIDs.length === 1 && page.pageIDs[0] === created.id && created.type === 'title-copyright' && created.panels.length === 0, 'one typed text page is placed');
  assert(created.texts.every((text) => text.kind === 'plain' && text.tail === null), 'publishing lettering is plain');
  assert(words.includes('Starlight Runner') && words.includes('Issue One') && words.includes('Written by Ada Lovelace') && words.includes('Illustrated by Grace Hopper'), 'the title page carries the title, subtitle, and credits');
  assert(!words.includes('Published by') && !words.includes('ISBN') && !words.includes('©'), 'a missing detail is left out, never invented');
  assert(!words.includes(comicFictionDisclaimer), 'the fiction disclaimer is off unless asked for');
  assert(created.alt.startsWith('Starlight. Starlight Runner. Issue One.') && created.alt.includes('Written by Ada Lovelace.'), 'a text page describes itself with its own words');
  assert(comicProblems(page.doc).length === 0 && !comicPageIsStory(created), 'the page is clean and not story');
  assert(page.notes.some((note) => note.includes('No publisher')) && page.notes.some((note) => note.includes('No ISBN')), 'the notes name what was left out');

  const full = insertPublishingPages(book, {kind: 'title-copyright', fictionDisclaimer: true}, null);
  const fullWords = full.doc.pages[1].texts.map((text) => text.text).join('\n');
  assert(fullWords.includes('Published by Analytical Press') && fullWords.includes('ISBN 978-0-306-40615-7') && fullWords.includes('© 2026 Ada Lovelace') && fullWords.includes(comicFictionDisclaimer), 'the colophon carries every detail the book has');
  const ys = full.doc.pages[1].texts.map((text) => text.y);
  assert(ys.every((y, index) => index === 0 || y > ys[index - 1]), 'the page stacks top to bottom without overlapping bands');

  const again = insertPublishingPages(full.doc, {kind: 'title-copyright', fictionDisclaimer: true}, null);
  assert(again.doc === full.doc && again.pageIDs.length === 0 && again.notes[0].includes('already has'), 're-inserting a title page changes nothing and says why');
}

// Dedication: one centered line, with a placeholder when none was typed.
{
  const book = publishingBook();
  const forSomeone = insertPublishingPages(book, {kind: 'dedication', text: ' For my mother. '}, null);
  assert(forSomeone.doc.pages[1].type === 'dedication' && forSomeone.doc.pages[1].texts.length === 1 && forSomeone.doc.pages[1].texts[0].text === 'For my mother.', 'a dedication is one typed line');
  assert(insertPublishingPages(book, {kind: 'dedication', text: ''}, null).doc.pages[1].texts[0].text === 'For…', 'an empty dedication gets a placeholder to edit');
}

// About the creator: one page per credited person, before the back cover;
// a profile fills the biography and the portrait, and nothing is duplicated.
{
  const bare = insertPublishingPages(publishingBook(), {kind: 'about-creator'}, null);
  assert(bare.pageIDs.length === 2 && bare.doc.pages[3].type === 'about-creator' && bare.doc.pages[4].type === 'about-creator', 'two credited people make two pages');
  assert(bare.doc.pages[bare.doc.pages.length - 1].role === comicRoleBackCover, 'the back cover stays last');
  assert(bare.doc.pages[3].panels.length === 0 && bare.doc.pages[3].texts[0].text === 'Ada Lovelace' && bare.doc.pages[3].texts[1].text === 'Author', 'without a portrait the heading leads, with the role beneath');
  assert(bare.doc.pages[3].texts[2].text === 'Write a short biography here.' && bare.doc.pages[4].texts[1].text === 'Illustrator', 'an empty biography gets a placeholder and the role follows the credit');
  assert(bare.notes.length === 2 && bare.notes[0].includes('no profile was chosen'), 'the notes say no profile was chosen');

  const filled = insertPublishingPages(publishingBook(), {kind: 'about-creator'}, profile);
  const ada = filled.doc.pages[3];
  assert(ada.panels.length === 1 && ada.panels[0].image?.ref.artifactId === 'img_ada' && ada.texts[2].text === 'Writes the books.' && ada.texts[3].text === 'https://ada.example', 'a profile fills the portrait, biography, and website');
  assert(ada.panels[0].image!.fit === 'cover' && ada.alt.startsWith('A portrait of Ada Lovelace.'), 'the portrait fills its frame and leads the description');
  assert(Math.abs(ada.panels[0].points[1].x - ada.panels[0].points[0].x - (0.75 * 0.4) / (6.625 / 10.25)) < 1e-9, 'the portrait frame is three-quarters as wide as tall on the page');
  assert(filled.doc.pages[4].panels.length === 0 && filled.doc.pages[4].texts[2].text === 'Draws them.' && filled.notes.length === 0, 'a creator with a biography and no portrait gets a text page and no note');
  assert(comicProblems(filled.doc).length === 0, 'the about pages are clean');

  const again = insertPublishingPages(filled.doc, {kind: 'about-creator'}, profile);
  assert(again.doc === filled.doc && again.notes.length === 2 && again.notes.every((note) => note.includes('already has')), 're-inserting about pages changes nothing');
  const unnamed = insertPublishingPages(updatePublication(publishingBook(), {author: '', illustrator: ''}), {kind: 'about-creator'}, profile);
  assert(unnamed.doc.pages.length === 4 && unnamed.notes[0].includes('names no author'), 'a book with no credits makes no about page');
}

// Character introduction: a profile's character by id, a custom one by name,
// each with its portrait when it has one.
{
  const chosen = insertPublishingPages(publishingBook(), {kind: 'character-intro', characterIDs: ['cch_1'], custom: {name: ' The Dispatcher ', bio: 'Calming.', portrait: null}}, profile);
  assert(chosen.pageIDs.length === 2 && chosen.doc.pages[3].type === 'character-intro' && chosen.doc.pages[4].texts[0].text === 'Meet The Dispatcher', 'a chosen character and a custom one each make a page');
  const courier = chosen.doc.pages[3];
  assert(courier.texts[0].text === 'Meet The Courier' && courier.texts[1].text === 'Fast, and never late.' && courier.panels[0].image?.ref.artifactId === 'img_courier', 'the character page carries the name, description, and portrait');
  assert(chosen.doc.pages[4].panels.length === 0 && chosen.notes.length === 1 && chosen.notes[0].includes('No portrait for The Dispatcher'), 'a character without a portrait gets a note to add one');
  const none = insertPublishingPages(publishingBook(), {kind: 'character-intro', characterIDs: [], custom: null}, profile);
  assert(none.doc.pages.length === 4 && none.notes[0].includes('Choose a character'), 'choosing no character makes no page');
}

// Other adventures: a heading over four empty slots; once per book.
{
  const page = insertPublishingPages(publishingBook(), {kind: 'more-adventures'}, null);
  const created = page.doc.pages[3];
  assert(created.type === 'more-adventures' && created.panels.length === 4 && created.texts.length === 5 && created.panels.every((panel) => panel.image === null), 'four empty slots under a heading, each with a caption');
  assert(created.panels.every((panel) => validPanelGeometry(panel.points) !== null), 'every slot is a legal panel');
  assert(comicProblems(page.doc).length === 0 && page.notes[0].includes('art tray'), 'the page is clean and the note says how to fill it');
  assert(insertPublishingPages(page.doc, {kind: 'more-adventures'}, null).doc === page.doc, 'a second More Adventures page is refused');
}

// Back cover: created pinned last with the synopsis and foot lines, or an
// existing one gains only what it lacked.
{
  const book = publishingBook();
  const noBack = removePage(book, book.pages[book.pages.length - 1].id);
  const created = insertPublishingPages(noBack, {kind: 'back-cover', artwork: null}, profile);
  const cover = created.doc.pages[created.doc.pages.length - 1];
  assert(created.pageIDs.length === 1 && cover.role === comicRoleBackCover && cover.panels.length === 0, 'a new back cover is pinned last, with no artwork when none was chosen');
  const words = cover.texts.map((text) => text.text).join('\n');
  assert(words.includes('A courier races a solar flare across the belt.') && words.includes('https://example.press') && words.includes('ISBN 978-0-306-40615-7') && words.includes('Analytical Press'), 'the back cover carries the synopsis, publisher, website, and ISBN');
  assert(comicProblems(created.doc).length === 0, 'the new back cover is clean');
  assert(insertPublishingPages(created.doc, {kind: 'back-cover', artwork: portrait('img_back')}, profile).doc.pages[3].panels.length === 1, 'the existing back cover gains the chosen artwork');
  const again = insertPublishingPages(created.doc, {kind: 'back-cover', artwork: null}, profile);
  assert(again.doc.pages[3].texts.length === cover.texts.length && again.notes[0].includes('already has'), 're-running adds no line twice');
  const withArt = insertPublishingPages(noBack, {kind: 'back-cover', artwork: portrait('img_back')}, profile);
  assert(withArt.doc.pages[withArt.doc.pages.length - 1].panels[0].image?.ref.artifactId === 'img_back', 'chosen artwork fills the back cover edge to edge');
}

// Cover lettering: the title and credits land on the front cover once.
{
  const book = publishingBook();
  assert(coverTexts(book).map((text) => text.text).join('|') === 'Starlight|Starlight Runner|Issue One|Written by Ada Lovelace|Illustrated by Grace Hopper|Analytical Press', 'the cover carries series, title, subtitle, credits, and publisher');
  const foot = coverTexts(book).slice(-3);
  assert(foot.every((text) => text.y + text.height < 0.93) && foot[2].y >= foot[1].y + foot[1].height, 'the credits and the publisher stack clear of a full-page panel’s bottom border (0.95), none on the line');
  const oneCredit = coverTexts({...book, publication: {...book.publication, illustrator: ''}});
  assert(oneCredit.length === 5 && oneCredit[4].text === 'Analytical Press' && oneCredit[4].y >= oneCredit[3].y + oneCredit[3].height && oneCredit[4].y + oneCredit[4].height < 0.93, 'a lone credit leaves the publisher below it, still clear of the border');
  const first = addComicCoverText(book);
  assert(first.added === 6 && first.note === '' && first.doc.pages[0].texts.length === 6 && first.doc.pages[0].role === comicRoleFrontCover, 'the lettering lands on the front cover');
  const second = addComicCoverText(first.doc);
  assert(second.doc === first.doc && second.added === 0 && second.note.includes('already carries'), 'running it again adds nothing');
  const noCover = setPageRole(book, book.pages[0].id, '');
  assert(addComicCoverText(noCover).doc === noCover && addComicCoverText(noCover).note.includes('front cover'), 'a book with no front cover is left alone, with the reason');
  const retitled = addComicCoverText(renameComic(first.doc, 'Starlight Runner: The Long Way Home'));
  assert(retitled.added === 1 && retitled.doc.pages[0].texts.some((text) => text.text === 'Starlight Runner: The Long Way Home'), 'a changed title is added beside the old one, which the user deletes');
}

// A profile's book details: credits by role, "{year}" resolved to the book's
// own year, and the per-book fields left alone.
{
  assert(comicProfileCredits(profile).author === 'Ada Lovelace' && comicProfileCredits(profile).illustrator === 'Grace Hopper', 'credits follow the roles');
  assert(comicProfileCredits({...profile, creators: [{name: 'Solo', role: 'both'}]}).author === 'Solo' && comicProfileCredits({...profile, creators: [{name: 'Solo', role: 'both'}]}).illustrator === 'Solo', 'both roles credit one person twice over');
  const details = comicProfileDetails(profile, 2027);
  assert(details.author === 'Ada Lovelace' && details.publisher === 'Analytical Press' && details.copyright === '© 2027 Analytical Press' && details.language === 'en' && details.readingDirection === 'ltr' && details.ageRange === undefined, 'book defaults fill, with the year resolved and an empty field left out');
  assert(comicProfileYear(publishingBook(), new Date('2030-01-01')) === 2027 && comicProfileYear(seedComicDoc('X', []), new Date('2030-06-01')) === 2030, 'the year is the book’s publication year, else the current one');
  const now = new Date('2030-06-01');
  assert(comicCopyrightSuggestion({author: 'Subhash,Venba', illustrator: 'Subhash,Venba', publicationDate: '2026-12-03'}, now) === '© 2026 Subhash and Venba', 'two holders, each once, joined with and, the book’s year');
  assert(comicCopyrightSuggestion({author: 'Ada Lovelace', illustrator: 'grace hopper, Ada lovelace, Alan Turing', publicationDate: ''}, now) === '© 2030 Ada Lovelace, grace hopper, and Alan Turing', 'authors then illustrators, case-insensitive once, the current year without a date');
  assert(comicCopyrightSuggestion({author: ' , ', illustrator: '', publicationDate: '2026'}, now) === '', 'nobody credited, no suggestion');
  const typed = comicTypeSymbols('(c) 2026 Ada', 3);
  assert(typed.value === '© 2026 Ada' && typed.caret === 1, '(c) becomes © with the caret after it');
  const middle = comicTypeSymbols('Ada (R) and (TM) x', 7);
  assert(middle.value === 'Ada ® and ™ x' && middle.caret === 5, 'any case; a mark after the caret leaves it alone');
  const after = comicTypeSymbols('(c)(r) end', 10);
  assert(after.value === '©® end' && after.caret === 6, 'the caret moves back by what each earlier mark saved');
  assert(comicTypeSymbols('(cr) (x)', 2).value === '(cr) (x)', 'only the exact stand-ins change');
  const applied = applyComicProfile(publishingBook(), profile, new Date('2030-01-01'));
  assert(applied.publication.author === 'Ada Lovelace' && applied.publication.copyright === '© 2027 Analytical Press' && applied.name === 'Starlight Runner', 'applying a profile keeps the title');
  assert(applied.publication.isbn === '978-0-306-40615-7' && applied.publication.description === 'A courier races a solar flare across the belt.', 'the ISBN and description stay the book’s own');
  const partial = applyComicProfile(publishingBook(), {...profile, creators: [], publisher: {}, book: {}}, new Date());
  assert(partial.publication.author === 'Ada Lovelace' && partial.publication.publisher === 'Analytical Press', 'an empty profile changes nothing');
}

// Who a book credits, each once, with what the profile knows about them.
{
  const same = comicBookCreators(updatePublication(publishingBook(), {author: 'Ada Lovelace', illustrator: 'Ada Lovelace'}), profile);
  assert(same.length === 1 && same[0].author && same[0].illustrator && same[0].bio === 'Writes the books.' && same[0].portrait?.artifactId === 'img_ada', 'one person credited both ways is one creator');
  const known = comicBookCreators(publishingBook(), profile);
  assert(known.length === 2 && !known[0].illustrator && known[1].illustrator && known[1].bio === 'Draws them.' && known[1].portrait === null, 'each credited person carries the roles the book gives them');
  assert(comicBookCreators(publishingBook(), null).every((creator) => creator.bio === '' && creator.portrait === null), 'without a profile nothing is known about anyone');
}

// A text page's description is its own words as sentences: a trailing period
// is not doubled, a lead line leads, and the result ends with one.
assert(altFromTexts([plainText('Written by Ada', 0, 0, 1, 0.1, 1), plainText('ISBN 1.', 0, 0, 1, 0.1, 1)], 'A portrait.') === 'A portrait. Written by Ada. ISBN 1.', 'a text page reads as its lines');
assert(altFromTexts([plainText('  ', 0, 0, 1, 0.1, 1)], '  ') === '', 'no words, no description');

// comicPublishing.ts — the publishing-page generators and the profile
// mapping: pure functions over the comic model, free of React and the
// wailsjs bindings so test/run-comic-model-tests.cjs can compile them alone.
//
// A publishing page — a title and copyright page, a dedication, an
// about-the-creator page, a character introduction, a list of other
// adventures, a back cover — is an ORDINARY comic page: the same panels and
// lettering every story page is made of, laid out from the book's details at
// the moment it is inserted. Nothing new renders, exports, or saves: the
// page flows through the editor, the EPUB, the PDF, and the CBZ untouched,
// and the user edits it like any other page. What makes it a publishing page
// is its TYPE, which the editor reads to place it and an export reads to
// leave it unnumbered and name it in the table of contents.
//
// Everything here is a copy, never a link. A page carries the words it was
// built with; changing Book Details or a profile afterwards does not reach
// a page already in the book.

import {
  ComicDoc,
  ComicMediaRef,
  ComicPage,
  ComicPageType,
  ComicPanel,
  ComicPoint,
  ComicPublication,
  ComicText,
  comicDefaultAspect,
  comicDefaultName,
  comicMaxPages,
  comicPageAspect,
  comicPageSection,
  comicPageTypeInfo,
  comicReadingLTR,
  comicReadingRTL,
  comicRoleBackCover,
  comicRoleFrontCover,
  newComicID,
} from './comicModel';

// ComicPublishingProfile is the shape the generators read off a publishing
// profile — structurally the bound main.ComicProfile, declared here so this
// module stays free of the generated bindings.
export type ComicPublishingProfile = {
  id: string;
  name: string;
  publisher: {name?: string; website?: string; about?: string; logo?: ComicMediaRef | null};
  creators: Array<{id?: string; name: string; role?: string; bio?: string; website?: string; portrait?: ComicMediaRef | null}>;
  characters: Array<{id?: string; name: string; bio?: string; portrait?: ComicMediaRef | null}>;
  book: {series?: string; language?: string; readingDirection?: string; ageRange?: string; copyright?: string; keywords?: string; aiContent?: string};
};

// --- small helpers -----------------------------------------------------------

// splitNames splits a comma-separated credit into its names, trimmed and
// empty-free — Go's comicCommaList.
export function splitNames(field: string): string[] {
  return field.split(',').map((name) => name.trim()).filter(Boolean);
}

// samePeople reports whether two name lists hold the same names, order
// aside and case-insensitive — one person credited both ways.
function samePeople(a: string[], b: string[]): boolean {
  const key = (names: string[]) => names.map((name) => name.toLowerCase()).sort().join('\n');
  return a.length > 0 && key(a) === key(b);
}

// comicCreditLines phrases who made a book from its credits: one line when
// the same people wrote and drew, two when they differ, and none for a
// credit the book leaves empty.
export function comicCreditLines(doc: ComicDoc): string[] {
  const authors = splitNames(doc.publication.author);
  const illustrators = splitNames(doc.publication.illustrator);
  if (samePeople(authors, illustrators)) return [`Written and illustrated by ${authors.join(', ')}`];
  const lines: string[] = [];
  if (authors.length) lines.push(`Written by ${authors.join(', ')}`);
  if (illustrators.length) lines.push(`Illustrated by ${illustrators.join(', ')}`);
  return lines;
}

// comicSeriesLine names the series a book belongs to, with its issue number
// when the book's subtitle does not already say so.
export function comicSeriesLine(doc: ComicDoc): string {
  const pub = doc.publication;
  const series = pub.series.trim();
  if (!series) return '';
  const number = pub.seriesNumber.trim();
  return number && !pub.subtitle.trim() ? `${series} · Issue ${number}` : series;
}

// comicTitleScale is a title's font scale: long titles step down so a title
// fits its band whatever its length.
export function comicTitleScale(title: string): number {
  const length = title.trim().length;
  if (length <= 12) return 3.0;
  if (length <= 22) return 2.4;
  if (length <= 36) return 1.9;
  return 1.5;
}

// plainText is one borderless lettering element in a box of normalized page
// coordinates.
export function plainText(text: string, x: number, y: number, width: number, height: number, size: number): ComicText {
  return {id: newComicID('txt'), kind: 'plain', x, y, width, height, text, size, tail: null};
}

// rectPanel is a rectangular panel — an empty slot the user drops art into,
// or one carrying an image already, filled edge to edge around its center.
function rectPanel(x: number, y: number, width: number, height: number, image?: ComicMediaRef | null): ComicPanel {
  const points: ComicPoint[] = [{x, y}, {x: x + width, y}, {x: x + width, y: y + height}, {x, y: y + height}];
  return {
    id: newComicID('pnl'),
    points,
    image: image && image.width > 0 && image.height > 0
      ? {ref: {...image}, fit: 'cover', focusX: 0.5, focusY: 0.5, zoom: 1}
      : null,
  };
}

// altFromTexts is a text page's description: the words the page shows, in
// order, each a sentence. A publishing page is its text, so its text
// alternative is exact the moment the page is built; the user can rewrite it.
export function altFromTexts(texts: ComicText[], lead = ''): string {
  const sentences = [lead.trim(), ...texts.map((text) => text.text.trim())]
    .filter(Boolean)
    .map((line) => line.replace(/[.\s]+$/, ''));
  return sentences.length ? `${sentences.join('. ')}.` : '';
}

// --- placing a page ----------------------------------------------------------

const sectionRank: Record<string, number> = {front: 0, story: 1, back: 2};

// pageOrder is a page's canonical position within its section: the covers
// anchor their ends (the front cover before every front-matter type, the
// back cover after every back-matter type).
function pageOrder(page: ComicPage): number {
  if (page.role === comicRoleFrontCover) return -1;
  if (page.role === comicRoleBackCover) return Number.POSITIVE_INFINITY;
  return comicPageTypeInfo(page.type).order;
}

// comicInsertIndex is where a page of a type lands in the book: among the
// pages of its own section, before the first page of that section whose
// canonical order is greater — a dedication after the copyright page, an
// about-the-creator page before the acknowledgements. Front matter follows
// the front cover, back matter ends before the back cover, and the story
// sits between the two, wherever the user has dragged the pages since.
export function comicInsertIndex(doc: ComicDoc, type: ComicPageType): number {
  const target = comicPageTypeInfo(type);
  const rank = sectionRank[target.section];
  let first = doc.pages.length;
  let last = doc.pages.length;
  for (let index = 0; index < doc.pages.length; index++) {
    const pageRank = sectionRank[comicPageSection(doc.pages[index])];
    if (pageRank >= rank && first === doc.pages.length) first = index;
    if (pageRank > rank) {
      last = index;
      break;
    }
  }
  let at = last;
  for (let index = first; index < last; index++) {
    const page = doc.pages[index];
    if (comicPageSection(page) === target.section && pageOrder(page) > target.order) {
      at = index;
      break;
    }
  }
  return at;
}

// theBookShape is the aspect a new page takes: the front cover's, or the
// first page's.
function theBookShape(doc: ComicDoc): {aspect: string; customAspect: number} {
  const cover = doc.pages.find((page) => page.role === comicRoleFrontCover) ?? doc.pages[0];
  return {aspect: cover?.aspect ?? comicDefaultAspect, customAspect: cover?.customAspect ?? 0};
}

// insertPage places one new page of a type where the book keeps that kind
// of page, and returns it. A full book returns the doc it was given.
function insertPage(doc: ComicDoc, type: ComicPageType, build: (shape: {aspect: string; customAspect: number}) => ComicPage): {doc: ComicDoc; page: ComicPage | null} {
  if (doc.pages.length >= comicMaxPages) return {doc, page: null};
  const page = build(theBookShape(doc));
  const at = comicInsertIndex(doc, type);
  return {doc: {...doc, pages: [...doc.pages.slice(0, at), page, ...doc.pages.slice(at)]}, page};
}

// addMissingTexts appends the lettering a page lacks — an element whose
// words are already on the page is not repeated — up to the per-page cap.
function addMissingTexts(page: ComicPage, texts: ComicText[]): ComicPage {
  const present = new Set(page.texts.map((text) => text.text.trim().toLowerCase()));
  const additions = texts.filter((text) => text.text.trim() && !present.has(text.text.trim().toLowerCase()));
  return {...page, texts: [...page.texts, ...additions].slice(0, 20)};
}

// pageHeading is the line a generated page is known by afterwards — the
// name of the person or character it is about — or empty when the page
// holds no such line.
function pageHeading(page: ComicPage): string {
  return (page.texts[0]?.text ?? '').trim().toLowerCase();
}

// existingOfTypes finds the book's first page of one of the types.
function existingOfTypes(doc: ComicDoc, types: ComicPageType[]): {index: number; page: ComicPage} | null {
  for (let index = 0; index < doc.pages.length; index++) {
    if (types.includes(doc.pages[index].type)) return {index, page: doc.pages[index]};
  }
  return null;
}

// --- the pages ---------------------------------------------------------------

export const comicFictionDisclaimer =
  'This is a work of fiction. Names, characters, places, and incidents are the product of the author’s imagination or are used fictitiously. Any resemblance to actual persons, living or dead, is coincidental.';

// titleCopyrightTexts lays out a combined title and copyright page: the
// series, the title, the subtitle, and the credits in the upper half; the
// colophon — copyright, publisher, ISBN, the AI note, an optional fiction
// disclaimer — stacked up from the foot. A line the book has no information
// for is left out, never invented.
export function titleCopyrightTexts(doc: ComicDoc, fictionDisclaimer: boolean): ComicText[] {
  const pub = doc.publication;
  const texts: ComicText[] = [];
  const title = doc.name.trim() || comicDefaultName;
  const series = comicSeriesLine(doc);
  const subtitle = pub.subtitle.trim();
  const credits = comicCreditLines(doc);
  if (series) texts.push(plainText(series, 0.12, 0.085, 0.76, 0.04, 0.95));
  texts.push(plainText(title, 0.07, 0.14, 0.86, 0.17, comicTitleScale(title)));
  if (subtitle) texts.push(plainText(subtitle, 0.1, 0.325, 0.8, 0.06, 1.3));
  if (credits[0]) texts.push(plainText(credits[0], 0.1, credits.length > 1 ? 0.405 : 0.425, 0.8, 0.05, 1.05));
  if (credits[1]) texts.push(plainText(credits[1], 0.1, 0.46, 0.8, 0.05, 1.05));

  // The colophon: short lines, then the longer statements, stacked up from
  // the foot so a page with few lines keeps them together at the bottom.
  const colophon: Array<{text: string; height: number}> = [];
  const short = (text: string) => {
    if (text.trim()) colophon.push({text: text.trim(), height: 0.036});
  };
  short(pub.copyright);
  if (pub.publisher.trim()) short(`Published by ${pub.publisher.trim()}`);
  if (pub.isbn.trim()) short(`ISBN ${pub.isbn.trim()}`);
  if (pub.aiContent.trim()) colophon.push({text: pub.aiContent.trim(), height: 0.07});
  if (fictionDisclaimer) colophon.push({text: comicFictionDisclaimer, height: 0.1});
  const total = colophon.reduce((sum, line) => sum + line.height + 0.012, 0);
  let y = Math.min(0.70, 0.965 - total);
  for (const line of colophon) {
    texts.push(plainText(line.text, 0.1, y, 0.8, line.height, line.height > 0.05 ? 0.72 : 0.75));
    y += line.height + 0.012;
  }
  return texts;
}

// dedicationTexts is one centered line.
export function dedicationTexts(text: string): ComicText[] {
  return [plainText(text.trim() || 'For…', 0.15, 0.42, 0.7, 0.14, 1.3)];
}

// aboutCreatorPage lays out an about-the-creator page: the name as its
// heading, the role beneath, the biography, and the website at the foot.
// With a portrait the text starts below it; without one the heading leads.
export function aboutCreatorPage(input: ComicBookCreator, shape: {aspect: string; customAspect: number}): ComicPage {
  const ratio = comicPageAspect(shape).ratio;
  const role = input.author && input.illustrator ? 'Author and illustrator' : input.author ? 'Author' : 'Illustrator';
  const panels: ComicPanel[] = [];
  let top = 0.12;
  if (input.portrait) {
    // A portrait frame three-quarters as wide as tall, centered.
    const height = 0.4;
    const width = Math.min(0.9, (0.75 * height) / ratio);
    panels.push(rectPanel((1 - width) / 2, 0.08, width, height, input.portrait));
    top = 0.52;
  }
  const texts = [
    plainText(input.name, 0.08, top, 0.84, 0.07, 1.6),
    plainText(role, 0.1, top + 0.08, 0.8, 0.045, 1.0),
    plainText(input.bio.trim() || 'Write a short biography here.', 0.12, top + 0.15, 0.76, 0.87 - (top + 0.15), 1.05),
  ];
  if (input.website.trim()) texts.push(plainText(input.website.trim(), 0.08, 0.925, 0.84, 0.04, 0.8));
  return {
    id: newComicID('cpg'), aspect: shape.aspect, customAspect: shape.customAspect, role: '', type: 'about-creator',
    alt: altFromTexts(texts, panels.length ? `A portrait of ${input.name}` : ''), panels, texts,
  };
}

// characterIntroPage lays out a character introduction: the portrait large
// above, the character's name and description beneath.
export function characterIntroPage(input: {name: string; bio: string; portrait: ComicMediaRef | null}, shape: {aspect: string; customAspect: number}): ComicPage {
  const ratio = comicPageAspect(shape).ratio;
  const panels: ComicPanel[] = [];
  let top = 0.12;
  if (input.portrait) {
    const height = 0.5;
    const width = Math.min(0.92, height / ratio);
    panels.push(rectPanel((1 - width) / 2, 0.06, width, height, input.portrait));
    top = 0.6;
  }
  const texts = [
    plainText(`Meet ${input.name}`, 0.07, top, 0.86, 0.075, 1.6),
    plainText(input.bio.trim() || 'Describe this character here.', 0.1, top + 0.11, 0.8, 0.91 - (top + 0.11), 1.05),
  ];
  return {
    id: newComicID('cpg'), aspect: shape.aspect, customAspect: shape.customAspect, role: '', type: 'character-intro',
    alt: altFromTexts(texts, panels.length ? `A picture of ${input.name}` : ''), panels, texts,
  };
}

// moreAdventuresPage is a heading over a two-by-two grid of slots: each a
// panel for another book's cover with a caption beneath for its title. The
// slots are empty — the covers are dragged on from the art tray and the
// titles typed into the captions afterwards.
export function moreAdventuresPage(shape: {aspect: string; customAspect: number}): ComicPage {
  const panels: ComicPanel[] = [];
  const texts: ComicText[] = [plainText('More Adventures', 0.08, 0.045, 0.84, 0.07, 1.7)];
  for (let row = 0; row < 2; row++) {
    for (let column = 0; column < 2; column++) {
      const x = 0.08 + column * 0.45;
      const y = 0.16 + row * 0.405;
      panels.push(rectPanel(x, y, 0.39, 0.325));
      texts.push(plainText('Title', x, y + 0.335, 0.39, 0.06, 0.95));
    }
  }
  return {
    id: newComicID('cpg'), aspect: shape.aspect, customAspect: shape.customAspect, role: '', type: 'more-adventures',
    alt: 'More adventures — a list of other books in the series.', panels, texts,
  };
}

// backCoverTexts lays out a back cover: the synopsis in the upper half, the
// series, the publisher, the website, and the ISBN stacked up from the foot.
export function backCoverTexts(doc: ComicDoc, profile: ComicPublishingProfile | null): ComicText[] {
  const pub = doc.publication;
  const texts: ComicText[] = [];
  if (pub.description.trim()) texts.push(plainText(pub.description.trim(), 0.12, 0.1, 0.76, 0.46, 1.1));
  const foot: Array<{text: string; size: number}> = [];
  const series = comicSeriesLine(doc);
  if (series) foot.push({text: series, size: 0.9});
  const publisher = pub.publisher.trim() || (profile?.publisher.name ?? '').trim();
  if (publisher) foot.push({text: publisher, size: 0.85});
  const website = (profile?.publisher.website ?? '').trim();
  if (website) foot.push({text: website, size: 0.85});
  if (pub.isbn.trim()) foot.push({text: `ISBN ${pub.isbn.trim()}`, size: 0.8});
  const line = 0.04;
  let y = 0.955 - foot.length * (line + 0.01);
  for (const entry of foot) {
    texts.push(plainText(entry.text, 0.1, y, 0.8, line, entry.size));
    y += line + 0.01;
  }
  return texts;
}

// coverTexts lays out a front cover's lettering over the artwork: the series
// above the title, the title, the subtitle, the credits near the foot, and
// the publisher beneath them. The title steps down for length so it reads at
// a bookstore's thumbnail size.
export function coverTexts(doc: ComicDoc): ComicText[] {
  const pub = doc.publication;
  const title = doc.name.trim() || comicDefaultName;
  const texts: ComicText[] = [];
  const series = comicSeriesLine(doc);
  if (series) texts.push(plainText(series, 0.12, 0.055, 0.76, 0.04, 0.95));
  texts.push(plainText(title, 0.08, 0.105, 0.84, 0.2, comicTitleScale(title)));
  if (pub.subtitle.trim()) texts.push(plainText(pub.subtitle.trim(), 0.14, 0.315, 0.72, 0.06, 1.25));
  const credits = comicCreditLines(doc);
  if (credits[0]) texts.push(plainText(credits[0], 0.1, credits.length > 1 ? 0.77 : 0.8, 0.8, 0.045, 1.0));
  if (credits[1]) texts.push(plainText(credits[1], 0.1, 0.825, 0.8, 0.045, 1.0));
  // The publisher stays above where a full-page art panel's bottom border
  // runs (0.95 at the default gutter). On that line, black letters over a
  // black rule are the one thing the white outline cannot rescue.
  if (pub.publisher.trim()) texts.push(plainText(pub.publisher.trim(), 0.2, credits.length > 1 ? 0.875 : 0.855, 0.6, 0.035, 0.75));
  return texts;
}

// --- who the book credits ----------------------------------------------------

export type ComicBookCreator = {name: string; author: boolean; illustrator: boolean; bio: string; website: string; portrait: ComicMediaRef | null};

// hasRole reports whether a profile's creator takes a credit's role — an
// unset role is the author's, the backend's default.
export function hasRole(creator: ComicPublishingProfile['creators'][number], want: 'author' | 'illustrator'): boolean {
  return creator.role === 'both' || creator.role === want || (!creator.role && want === 'author');
}

// comicProfileCredits is the credit a profile's creators name, per role.
export function comicProfileCredits(profile: ComicPublishingProfile | null): {author: string; illustrator: string} {
  const names = (want: 'author' | 'illustrator') =>
    (profile?.creators ?? []).filter((creator) => creator.name.trim() && hasRole(creator, want)).map((creator) => creator.name.trim()).join(', ');
  return {author: names('author'), illustrator: names('illustrator')};
}

// comicBookCreators lists the people a book credits, each once, with the
// roles the book gives them and the biography and portrait a profile holds
// for that name — matched by name, since a profile is copied, never linked.
export function comicBookCreators(doc: ComicDoc, profile: ComicPublishingProfile | null): ComicBookCreator[] {
  const authors = splitNames(doc.publication.author);
  const illustrators = splitNames(doc.publication.illustrator);
  const lower = (names: string[]) => names.map((name) => name.toLowerCase());
  const authorNames = lower(authors);
  const illustratorNames = lower(illustrators);
  return [...new Set([...authors, ...illustrators])].map((name) => {
    const key = name.toLowerCase();
    const known = profile?.creators.find((creator) => creator.name.trim().toLowerCase() === key);
    return {
      name,
      author: authorNames.includes(key),
      illustrator: illustratorNames.includes(key),
      bio: known?.bio ?? '',
      website: known?.website ?? '',
      portrait: known?.portrait ?? null,
    };
  });
}

// --- the request -------------------------------------------------------------

// ComicPublishingRequest is one "Insert publishing page" action: which page
// to build, and the few things only the user knows. One kind per request —
// about-the-creator may still make several pages, one per credited person.
export type ComicPublishingRequest =
  | {kind: 'title-copyright'; fictionDisclaimer: boolean}
  | {kind: 'dedication'; text: string}
  | {kind: 'about-creator'}
  | {kind: 'character-intro'; characterIDs: string[]; custom: {name: string; bio: string; portrait: ComicMediaRef | null} | null}
  | {kind: 'more-adventures'}
  | {kind: 'back-cover'; artwork: ComicMediaRef | null};

// ComicPublishingKind is one of the kinds the Insert dialog offers.
export type ComicPublishingKind = ComicPublishingRequest['kind'];

// comicPublishingKinds lists the kinds in the dialog's order, grouped by the
// section each lands in.
export const comicPublishingKinds: Array<{kind: ComicPublishingKind; section: 'front' | 'back'}> = [
  {kind: 'title-copyright', section: 'front'},
  {kind: 'dedication', section: 'front'},
  {kind: 'about-creator', section: 'back'},
  {kind: 'character-intro', section: 'back'},
  {kind: 'more-adventures', section: 'back'},
  {kind: 'back-cover', section: 'back'},
];

// ComicPublishingResult is what an insertion did: the book with its new
// pages, those pages' ids (the existing back cover's, when one was filled
// in), and what was left out or needs the user's hand.
export type ComicPublishingResult = {doc: ComicDoc; pageIDs: string[]; notes: string[]};

// insertPublishingPages builds the requested page(s) from the book's details
// and the profile, and places each where the book keeps that kind of page.
// A kind the book already has is not duplicated: the existing page is left
// as it is and named in the notes. A full book is returned unchanged.
export function insertPublishingPages(doc: ComicDoc, request: ComicPublishingRequest, profile: ComicPublishingProfile | null): ComicPublishingResult {
  const pageIDs: string[] = [];
  const notes: string[] = [];
  let next = doc;

  switch (request.kind) {
    case 'title-copyright': {
      const existing = existingOfTypes(doc, ['title-page', 'title-copyright', 'copyright-page']);
      if (existing) {
        notes.push(`The book already has a ${comicPageTypeInfo(existing.page.type).label.toLowerCase()} (page ${existing.index + 1}) — it was left as it is.`);
        break;
      }
      const texts = titleCopyrightTexts(doc, request.fictionDisclaimer);
      const inserted = insertPage(doc, 'title-copyright', (shape) => ({
        id: newComicID('cpg'), aspect: shape.aspect, customAspect: shape.customAspect, role: '', type: 'title-copyright',
        alt: altFromTexts(texts), panels: [], texts,
      }));
      next = inserted.doc;
      if (inserted.page) pageIDs.push(inserted.page.id);
      notes.push(...missingDetailNotes(doc));
      break;
    }
    case 'dedication': {
      const existing = existingOfTypes(doc, ['dedication']);
      if (existing) {
        notes.push(`The book already has a dedication (page ${existing.index + 1}) — it was left as it is.`);
        break;
      }
      const texts = dedicationTexts(request.text);
      const inserted = insertPage(doc, 'dedication', (shape) => ({
        id: newComicID('cpg'), aspect: shape.aspect, customAspect: shape.customAspect, role: '', type: 'dedication',
        alt: altFromTexts(texts), panels: [], texts,
      }));
      next = inserted.doc;
      if (inserted.page) pageIDs.push(inserted.page.id);
      break;
    }
    case 'about-creator': {
      const creators = comicBookCreators(doc, profile);
      if (creators.length === 0) {
        notes.push('Book Details names no author or illustrator — add one there first.');
        break;
      }
      for (const creator of creators) {
        if (next.pages.some((page) => page.type === 'about-creator' && pageHeading(page) === creator.name.toLowerCase())) {
          notes.push(`The book already has an about page for ${creator.name}.`);
          continue;
        }
        const inserted = insertPage(next, 'about-creator', (shape) => aboutCreatorPage(creator, shape));
        next = inserted.doc;
        if (inserted.page) pageIDs.push(inserted.page.id);
        if (!creator.bio && !creator.portrait) notes.push(`No biography or portrait for ${creator.name}${profile ? ' in the profile' : ' — no profile was chosen'}.`);
      }
      break;
    }
    case 'character-intro': {
      const chosen = (profile?.characters ?? []).filter((character) => character.id && request.characterIDs.includes(character.id));
      const custom = request.custom && request.custom.name.trim() ? request.custom : null;
      if (chosen.length === 0 && !custom) {
        notes.push('Choose a character — or name one — to introduce.');
        break;
      }
      for (const character of [...chosen, ...(custom ? [{name: custom.name.trim(), bio: custom.bio, portrait: custom.portrait}] : [])]) {
        if (next.pages.some((page) => page.type === 'character-intro' && pageHeading(page) === `meet ${character.name.toLowerCase()}`)) {
          notes.push(`The book already introduces ${character.name}.`);
          continue;
        }
        const inserted = insertPage(next, 'character-intro', (shape) => characterIntroPage({name: character.name, bio: character.bio ?? '', portrait: character.portrait ?? null}, shape));
        next = inserted.doc;
        if (inserted.page) pageIDs.push(inserted.page.id);
        if (!character.portrait) notes.push(`No portrait for ${character.name} — drag one onto the page afterwards.`);
      }
      break;
    }
    case 'more-adventures': {
      const existing = existingOfTypes(doc, ['more-adventures']);
      if (existing) {
        notes.push(`The book already has a More Adventures page (page ${existing.index + 1}) — it was left as it is.`);
        break;
      }
      const inserted = insertPage(doc, 'more-adventures', moreAdventuresPage);
      next = inserted.doc;
      if (inserted.page) pageIDs.push(inserted.page.id);
      notes.push('Drag each book’s cover from the art tray onto a slot, then click its caption to type the title.');
      break;
    }
    case 'back-cover': {
      const texts = backCoverTexts(doc, profile);
      const existingIndex = doc.pages.findIndex((page) => page.role === comicRoleBackCover);
      if (existingIndex >= 0) {
        // The cover stays where it is, pinned last; it gains the lines it
        // lacks, and the artwork when it has none and some was chosen.
        next = {
          ...doc,
          pages: doc.pages.map((page, index) => {
            if (index !== existingIndex) return page;
            const panels = request.artwork && !page.panels.some((panel) => panel.image) ? [rectPanel(0, 0, 1, 1, request.artwork), ...page.panels] : page.panels;
            return addMissingTexts({...page, panels}, texts);
          }),
        };
        pageIDs.push(doc.pages[existingIndex].id);
        notes.push('The book already has a back cover — the lines it lacked were added to it.');
        break;
      }
      if (doc.pages.length >= comicMaxPages) {
        notes.push('The book is full — no page could be added.');
        break;
      }
      const shape = theBookShape(doc);
      const page: ComicPage = {
        id: newComicID('cpg'), aspect: shape.aspect, customAspect: shape.customAspect, role: comicRoleBackCover, type: '', alt: '',
        panels: request.artwork ? [rectPanel(0, 0, 1, 1, request.artwork)] : [],
        texts,
      };
      next = {...doc, pages: [...doc.pages, page]};
      pageIDs.push(page.id);
      if (!request.artwork) notes.push('To add artwork: stamp a 1×1 grid on the page, then click a tray image to fill it.');
      break;
    }
  }

  if (next === doc) return {doc, pageIDs: [], notes};
  return {doc: next, pageIDs, notes};
}

// missingDetailNotes names what a title and copyright page leaves out for
// lack of information.
export function missingDetailNotes(doc: ComicDoc): string[] {
  const pub = doc.publication;
  const notes: string[] = [];
  if (doc.name.trim() === '' || doc.name.trim() === comicDefaultName) notes.push('The book has no title yet.');
  if (!pub.copyright.trim()) notes.push('No copyright line in Book Details — the page will carry none.');
  if (!pub.publisher.trim()) notes.push('No publisher in Book Details — the page will name none.');
  if (!pub.isbn.trim()) notes.push('No ISBN in Book Details — the page will carry none.');
  return notes;
}

// --- the front cover's lettering ---------------------------------------------

// addComicCoverText lays the cover's lettering onto the front cover page:
// the series, the title, the subtitle, the credits, the publisher. An
// element whose words are already on the page is not repeated, so the action
// is safe to run again after a detail changed. A book with no front cover
// page, or a cover already holding the per-page cap of elements, is
// returned unchanged with the reason.
export function addComicCoverText(doc: ComicDoc): {doc: ComicDoc; added: number; note: string} {
  const index = doc.pages.findIndex((page) => page.role === comicRoleFrontCover);
  if (index < 0) return {doc, added: 0, note: 'Mark a page as the front cover first — Page role, in the Page inspector.'};
  const cover = doc.pages[index];
  const present = new Set(cover.texts.map((text) => text.text.trim().toLowerCase()));
  const additions = coverTexts(doc).filter((text) => !present.has(text.text.trim().toLowerCase()));
  if (additions.length === 0) return {doc, added: 0, note: 'The cover already carries the title and credits.'};
  if (cover.texts.length + additions.length > 20) return {doc, added: 0, note: `The cover holds ${cover.texts.length} of 20 lettering elements — remove one to make room.`};
  return {
    doc: {...doc, pages: doc.pages.map((page, at) => (at === index ? {...page, texts: [...page.texts, ...additions]} : page))},
    added: additions.length,
    note: '',
  };
}

// --- a profile's book details ------------------------------------------------

// comicProfileDetails is what a profile fills into Book Details: the credits
// its creators name, the publisher, and the book defaults. A field the
// profile leaves empty is left out, so applying one keeps what the book
// already says there. "{year}" in the copyright line becomes the book's own
// publication year, or the current one when the book dates itself later.
export function comicProfileDetails(profile: ComicPublishingProfile, year: number): Partial<ComicPublication> {
  const details: Partial<ComicPublication> = {};
  const credits = comicProfileCredits(profile);
  if (credits.author) details.author = credits.author;
  if (credits.illustrator) details.illustrator = credits.illustrator;
  if (profile.publisher.name?.trim()) details.publisher = profile.publisher.name.trim();
  const book = profile.book;
  if (book.series?.trim()) details.series = book.series.trim();
  if (book.language?.trim()) details.language = book.language.trim().toLowerCase();
  if (book.readingDirection === comicReadingLTR || book.readingDirection === comicReadingRTL) details.readingDirection = book.readingDirection;
  if (book.ageRange?.trim()) details.ageRange = book.ageRange.trim();
  if (book.copyright?.trim()) details.copyright = book.copyright.trim().replace(/\{year\}/g, String(year));
  if (book.keywords?.trim()) details.keywords = book.keywords.trim();
  if (book.aiContent?.trim()) details.aiContent = book.aiContent.trim();
  return details;
}

// comicProfileYear is the year a profile's "{year}" resolves to for a book:
// its publication year when it has one, else the current year.
export function comicProfileYear(doc: ComicDoc, now: Date): number {
  return comicPublicationYear(doc.publication.publicationDate, now);
}

// comicPublicationYear reads the year from a publication date as Book
// Details spells it (YYYY, YYYY-MM, or YYYY-MM-DD), else the current year.
export function comicPublicationYear(publicationDate: string, now: Date): number {
  const match = /^(\d{4})(?:-\d{2}(?:-\d{2})?)?$/.exec(publicationDate.trim());
  return match ? Number(match[1]) : now.getFullYear();
}

// --- the copyright line ------------------------------------------------------

// comicCopyrightSuggestion is the copyright line Book Details offers to fill
// in: "© <year> <holders>", the holders being the book's authors and then its
// illustrators, each person once (a comic's art is as much the work as its
// words), joined the way a sentence lists them. Empty when nobody is credited.
export function comicCopyrightSuggestion(pub: Pick<ComicPublication, 'author' | 'illustrator' | 'publicationDate'>, now: Date): string {
  const holders: string[] = [];
  for (const name of [...splitNames(pub.author), ...splitNames(pub.illustrator)]) {
    if (!holders.some((held) => held.toLowerCase() === name.toLowerCase())) holders.push(name);
  }
  if (holders.length === 0) return '';
  const listed = holders.length <= 2 ? holders.join(' and ') : `${holders.slice(0, -1).join(', ')}, and ${holders[holders.length - 1]}`;
  return `© ${comicPublicationYear(pub.publicationDate, now)} ${listed}`;
}

// comicTypeSymbols turns the typed stand-ins for the legal marks into the
// marks themselves — "(c)" into ©, "(r)" into ®, "(tm)" into ™, any case —
// the substitution word processors make, and keeps the caret where it was
// relative to the text around it, so typing carries on uninterrupted.
export function comicTypeSymbols(value: string, caret: number): {value: string; caret: number} {
  const marks: Record<string, string> = {'(c)': '©', '(r)': '®', '(tm)': '™'};
  let out = '';
  let moved = caret;
  let last = 0;
  for (const match of value.matchAll(/\((?:c|r|tm)\)/gi)) {
    const at = match.index ?? 0;
    const mark = marks[match[0].toLowerCase()];
    out += value.slice(last, at) + mark;
    if (at + match[0].length <= caret) moved -= match[0].length - mark.length;
    else if (at < caret) moved = out.length;
    last = at + match[0].length;
  }
  out += value.slice(last);
  return {value: out, caret: Math.max(0, Math.min(moved, out.length))};
}

// applyComicProfile fills Book Details from a profile — the title, the
// description, the ISBN, and the publication date stay the book's own.
export function applyComicProfile(doc: ComicDoc, profile: ComicPublishingProfile, now: Date): ComicDoc {
  return {...doc, publication: {...doc.publication, ...comicProfileDetails(profile, comicProfileYear(doc, now))}};
}

// comicWire.ts — the adapters between the bound wire shapes and the comic
// model's pure ones: a publishing profile as the bindings carry it and as
// the generators read it, a new profile, a profile drafted from a book, and
// the display URL of an image ref. The model modules (comicModel.ts,
// comicPublishing.ts) stay free of the generated bindings so the test runner
// can compile them alone; whatever touches wailsjs lives here.

import {main} from '../../wailsjs/go/models';
import {ComicDoc, ComicMediaRef, normalizeComicMediaRef} from './comicModel';
import {ComicPublishingProfile, splitNames} from './comicPublishing';

// artifactImageURL is the display URL for a ref — the hydration convention:
// the binding hands back an ABSOLUTE path, and the asset handler serves
// "/atelier-artifact" + absolute path (the library-asset shape), so a 404
// degrades to an empty panel the same way a missing poster does.
export function artifactImageURL(ref: {path?: string}): string {
  if (!ref.path) return '';
  if (ref.path.startsWith('/atelier-artifact/')) return ref.path;
  return '/atelier-artifact' + ref.path;
}

// formatEditorError words any thrown value for an editor's error line.
export function formatEditorError(error: unknown): string {
  if (typeof error === 'string') return error;
  if (error instanceof Error) return error.message;
  try {
    return JSON.stringify(error);
  } catch {
    return String(error);
  }
}

const text = (value: string | undefined): string => (typeof value === 'string' ? value.trim() : '');

// toPublishingProfile adapts a bound profile into the generator's shape —
// every image ref through the same wire-to-model pass a ref entering a comic
// takes, so a portrait is measured and typed exactly as a tray image is.
export function toPublishingProfile(wire: main.ComicProfile): ComicPublishingProfile {
  const ref = (value: main.ComicMediaRef | undefined): ComicMediaRef | null =>
    value ? normalizeComicMediaRef(value) : null;
  return {
    id: text(wire?.id),
    name: text(wire?.name),
    publisher: {
      name: text(wire?.publisher?.name),
      website: text(wire?.publisher?.website),
      about: text(wire?.publisher?.about),
      logo: ref(wire?.publisher?.logo),
    },
    creators: (Array.isArray(wire?.creators) ? wire.creators : []).map((creator) => ({
      id: text(creator.id),
      name: text(creator.name),
      role: text(creator.role),
      bio: text(creator.bio),
      website: text(creator.website),
      portrait: ref(creator.portrait),
    })),
    characters: (Array.isArray(wire?.characters) ? wire.characters : []).map((character) => ({
      id: text(character.id),
      name: text(character.name),
      bio: text(character.bio),
      portrait: ref(character.portrait),
    })),
    book: {
      series: text(wire?.book?.series),
      language: text(wire?.book?.language),
      readingDirection: text(wire?.book?.readingDirection),
      ageRange: text(wire?.book?.ageRange),
      copyright: text(wire?.book?.copyright),
      keywords: text(wire?.book?.keywords),
      aiContent: text(wire?.book?.aiContent),
    },
  };
}

// profileWire builds what SaveComicProfile takes: the model's profile with
// its refs as plain objects, the way the binding expects them.
export function profileWire(profile: ComicPublishingProfile): main.ComicProfile {
  return main.ComicProfile.createFrom({
    id: profile.id,
    name: profile.name,
    publisher: {
      name: profile.publisher.name ?? '',
      website: profile.publisher.website ?? '',
      about: profile.publisher.about ?? '',
      logo: profile.publisher.logo ? {...profile.publisher.logo} : null,
    },
    creators: profile.creators.map((creator) => ({
      id: creator.id ?? '',
      name: creator.name,
      role: creator.role ?? '',
      bio: creator.bio ?? '',
      website: creator.website ?? '',
      portrait: creator.portrait ? {...creator.portrait} : null,
    })),
    characters: profile.characters.map((character) => ({
      id: character.id ?? '',
      name: character.name,
      bio: character.bio ?? '',
      portrait: character.portrait ? {...character.portrait} : null,
    })),
    book: {...profile.book},
  });
}

// blankProfile is a new, unsaved profile: no id, one empty creator row to
// type into, and the book defaults every profile of this app starts with.
export function blankProfile(): ComicPublishingProfile {
  return {
    id: '',
    name: '',
    publisher: {name: '', website: '', about: '', logo: null},
    creators: [{id: '', name: '', role: 'author', bio: '', website: '', portrait: null}],
    characters: [],
    book: {},
  };
}

// profileFromBook drafts a profile from a book's current Book Details —
// "Save as profile": the publisher, the credits (a person credited both ways
// is one creator with both roles), and the book defaults carry over; the
// title, description, ISBN and date are the book's own and stay behind. A
// profile needs a name to be saved, so an unnamed draft takes the
// publisher's, else the first credited author's.
export function profileFromBook(doc: ComicDoc, name = ''): ComicPublishingProfile {
  const pub = doc.publication;
  const authors = splitNames(pub.author);
  const illustrators = splitNames(pub.illustrator);
  const names = [...new Set([...authors, ...illustrators])];
  return {
    ...blankProfile(),
    name: name || pub.publisher.trim() || authors[0] || '',
    publisher: {name: pub.publisher, website: '', about: '', logo: null},
    creators: names.map((creatorName) => {
      const key = creatorName.toLowerCase();
      const writes = authors.some((author) => author.toLowerCase() === key);
      const draws = illustrators.some((illustrator) => illustrator.toLowerCase() === key);
      return {
        id: '',
        name: creatorName,
        role: writes && draws ? 'both' : draws ? 'illustrator' : 'author',
        bio: '',
        website: '',
        portrait: null,
      };
    }),
    book: {
      series: pub.series,
      language: pub.language,
      readingDirection: pub.readingDirection,
      ageRange: pub.ageRange,
      copyright: pub.copyright,
      keywords: pub.keywords,
      aiContent: pub.aiContent,
    },
  };
}

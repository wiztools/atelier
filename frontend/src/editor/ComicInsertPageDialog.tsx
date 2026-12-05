import {useEffect, useMemo, useState} from 'react';
import {main} from '../../wailsjs/go/models';
import {ComicDoc, ComicMediaRef} from './comicModel';
import {ComicPublishingKind, ComicPublishingProfile, ComicPublishingRequest, ComicPublishingResult, comicBookCreators, comicPublishingKinds, insertPublishingPages} from './comicPublishing';
import {toPublishingProfile} from './comicWire';

// One row of the Insert dialog's kind list: what the page is called and the
// one-line summary under it.
const KIND_COPY: Record<ComicPublishingKind, {label: string; hint: string}> = {
  'title-copyright': {label: 'Title & copyright', hint: 'Title, credits, copyright, publisher and ISBN from Book Details'},
  dedication: {label: 'Dedication', hint: 'One centered line'},
  'about-creator': {label: 'About the creator', hint: 'One page for each person the book credits'},
  'character-intro': {label: 'Character introduction', hint: 'A portrait with the character’s name and description'},
  'more-adventures': {label: 'More adventures', hint: 'A heading over four slots for other books’ covers'},
  'back-cover': {label: 'Back cover', hint: 'The synopsis, publisher, website and ISBN, over artwork if chosen'},
};

type Props = {
  doc: ComicDoc;
  // The saved profiles, as the bindings carry them.
  profiles: main.ComicProfile[];
  // True while another dialog (the profile manager, the image picker) is
  // open above this one: Escape belongs to that dialog.
  covered?: boolean;
  // onPickImage opens the editor's image picker for one image and resolves
  // to it — or to null when the picker is closed without choosing.
  onPickImage: () => Promise<ComicMediaRef | null>;
  onInsert: (result: ComicPublishingResult) => void;
  onManageProfiles: () => void;
  onClose: () => void;
};

// ComicInsertPageDialog builds a publishing page from Book Details and a
// profile and places it in the book. The result is previewed live — how
// many pages, and what was left out for lack of information — so nothing
// surprises the user after the page lands.
export function ComicInsertPageDialog({doc, profiles, covered, onPickImage, onInsert, onManageProfiles, onClose}: Props) {
  const [kind, setKind] = useState<ComicPublishingKind>('title-copyright');
  // Which profile fills the page in: null until the user chooses, which
  // means the first profile — and follows it when the list changes under
  // this dialog (a profile saved from the manager above it). '' is the
  // user's own "No profile".
  const [profileChoice, setProfileChoice] = useState<string | null>(null);
  const [fictionDisclaimer, setFictionDisclaimer] = useState(true);
  const [dedication, setDedication] = useState('');
  const [characterIDs, setCharacterIDs] = useState<string[]>([]);
  const [customName, setCustomName] = useState('');
  const [customBio, setCustomBio] = useState('');
  const [customPortrait, setCustomPortrait] = useState<ComicMediaRef | null>(null);
  const [artwork, setArtwork] = useState<ComicMediaRef | null>(null);
  const [picking, setPicking] = useState<'' | 'portrait' | 'artwork'>('');

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !picking && !covered) {
        event.preventDefault();
        onClose();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [picking, covered, onClose]);

  const selectedWire = profiles.find((candidate) => candidate.id === (profileChoice ?? profiles[0]?.id));
  const profile: ComicPublishingProfile | null = useMemo(() => (selectedWire ? toPublishingProfile(selectedWire) : null), [selectedWire]);

  const request: ComicPublishingRequest = useMemo(() => {
    switch (kind) {
      case 'title-copyright':
        return {kind, fictionDisclaimer};
      case 'dedication':
        return {kind, text: dedication};
      case 'about-creator':
        return {kind};
      case 'character-intro':
        return {
          kind,
          characterIDs,
          custom: customName.trim() ? {name: customName, bio: customBio, portrait: customPortrait} : null,
        };
      case 'back-cover':
        return {kind, artwork};
      default:
        return {kind: 'more-adventures'};
    }
  }, [kind, fictionDisclaimer, dedication, characterIDs, customName, customBio, customPortrait, artwork]);

  // The insertion is computed, not guessed at: the same result the confirm
  // commits is what the dialog shows.
  const preview = useMemo(() => insertPublishingPages(doc, request, profile), [doc, request, profile]);

  const pick = async (target: 'portrait' | 'artwork') => {
    setPicking(target);
    try {
      const ref = await onPickImage();
      if (target === 'portrait') setCustomPortrait(ref);
      else setArtwork(ref);
    } finally {
      setPicking('');
    }
  };

  const credited = comicBookCreators(doc, null).map((creator) => creator.name);
  const chooseKind = (next: ComicPublishingKind) => {
    setKind(next);
    // A character introduction defaults to every character the profile holds.
    if (next === 'character-intro') setCharacterIDs((current) => (current.length ? current : (profile?.characters ?? []).map((character) => character.id ?? '')));
  };

  return (
    <div className="comic-modal-backdrop" role="dialog" aria-modal="true" aria-labelledby="comic-insert-title" onClick={onClose}>
      <form className="comic-modal" onSubmit={(event) => {event.preventDefault(); onInsert(preview);}} onClick={(event) => event.stopPropagation()}>
        <div className="comic-modal-head">
          <h3 id="comic-insert-title">Insert publishing page</h3>
          <button type="button" className="comic-modal-close" onClick={onClose} aria-label="Close">×</button>
        </div>
        <div className="comic-modal-body">
          <p className="hint">
            A publishing page is an ordinary comic page laid out from Book Details and placed where the book keeps that kind of page. It takes no page number, is named in the EPUB’s table of contents, and can be edited like any other page afterwards. Existing pages are never changed.
          </p>

          <div className="comic-modal-grid">
            <label className="comic-field" title="A profile supplies biographies, portraits and the publisher’s website. It is copied in, never linked">
              <span>Fill from profile</span>
              <select value={selectedWire?.id ?? ''} onChange={(event) => setProfileChoice(event.target.value)}>
                <option value="">No profile</option>
                {profiles.map((candidate) => (
                  <option key={candidate.id} value={candidate.id}>{candidate.name || 'Untitled profile'}</option>
                ))}
              </select>
            </label>
            <div className="comic-field">
              <span>&nbsp;</span>
              <button type="button" onClick={onManageProfiles} title="Edit your profiles — publisher, creators, characters, and the details each book starts from">Manage profiles…</button>
            </div>
          </div>

          <div className="comic-insert-kinds">
            {(['front', 'back'] as const).map((section) => (
              <div className="comic-export-section" key={section}>
                <strong>{section === 'front' ? 'Front matter' : 'Back matter'}</strong>
                <div className="comic-format-list">
                  {comicPublishingKinds.filter((entry) => entry.section === section).map((entry) => (
                    <label key={entry.kind} className={`comic-check-row${kind === entry.kind ? ' chosen' : ''}`}>
                      <input type="radio" name="comic-publishing-kind" checked={kind === entry.kind} onChange={() => chooseKind(entry.kind)} />
                      <span>
                        <span className="comic-check-label">{KIND_COPY[entry.kind].label}</span>
                        <span className="comic-check-hint">{KIND_COPY[entry.kind].hint}</span>
                      </span>
                    </label>
                  ))}
                </div>
              </div>
            ))}
          </div>

          {kind === 'title-copyright' ? (
            <label className="comic-check-inline">
              <input type="checkbox" checked={fictionDisclaimer} onChange={(event) => setFictionDisclaimer(event.target.checked)} />
              <span>Include a “work of fiction” disclaimer</span>
            </label>
          ) : null}
          {kind === 'dedication' ? (
            <label className="comic-field">
              <span>Dedication</span>
              <input value={dedication} onChange={(event) => setDedication(event.target.value)} placeholder="For…" />
            </label>
          ) : null}
          {kind === 'about-creator' ? (
            <p className="hint">
              {credited.length
                ? `One page each for ${credited.join(', ')} — the people Book Details credits.`
                : 'Book Details names no author or illustrator yet.'}
            </p>
          ) : null}
          {kind === 'character-intro' ? (
            <div className="comic-export-section">
              {profile && profile.characters.length > 0 ? (
                <div className="comic-format-list">
                  {profile.characters.map((character) => (
                    <label key={character.id ?? character.name} className="comic-check-inline">
                      <input
                        type="checkbox"
                        checked={characterIDs.includes(character.id ?? '')}
                        onChange={(event) => setCharacterIDs((current) => (event.target.checked ? [...current, character.id ?? ''] : current.filter((id) => id !== character.id)))}
                      />
                      <span>Introduce {character.name}{character.portrait ? '' : ' — no portrait in the profile'}</span>
                    </label>
                  ))}
                </div>
              ) : (
                <p className="hint">{profile ? 'The profile lists no characters.' : 'Choose a profile to pick from its recurring characters, or name a character below.'}</p>
              )}
              <div className="comic-modal-grid">
                <label className="comic-field">
                  <span>Another character</span>
                  <input value={customName} onChange={(event) => setCustomName(event.target.value)} placeholder="Name — leave empty for none" />
                </label>
                <div className="comic-field">
                  <span>&nbsp;</span>
                  <button type="button" onClick={() => void pick('portrait')}>
                    {picking === 'portrait' ? 'Pick in the image list…' : customPortrait ? 'Replace portrait…' : 'Choose portrait…'}
                  </button>
                </div>
              </div>
              {customName.trim() ? (
                <label className="comic-field">
                  <span>Description</span>
                  <textarea rows={3} value={customBio} onChange={(event) => setCustomBio(event.target.value)} placeholder="Who this character is" />
                </label>
              ) : null}
            </div>
          ) : null}
          {kind === 'back-cover' ? (
            <div className="comic-export-section">
              <div className="comic-field">
                <span>Artwork (optional)</span>
                <button type="button" onClick={() => void pick('artwork')}>
                  {picking === 'artwork' ? 'Pick in the image list…' : artwork ? 'Replace artwork…' : 'Choose artwork…'}
                </button>
              </div>
            </div>
          ) : null}

          {preview.notes.length > 0 ? (
            <div className="comic-export-box comic-export-warnings">
              <strong>Before you insert</strong>
              <ul>
                {preview.notes.map((note, index) => (
                  <li key={index}>{note}</li>
                ))}
              </ul>
            </div>
          ) : null}
        </div>
        <div className="comic-modal-foot">
          <button type="button" onClick={onClose}>Cancel</button>
          <button type="submit" className="editor-generate" disabled={preview.pageIDs.length === 0}>
            {preview.pageIDs.length === 0 ? 'Nothing to insert' : preview.pageIDs.length === 1 ? 'Insert page' : `Insert ${preview.pageIDs.length} pages`}
          </button>
        </div>
      </form>
    </div>
  );
}

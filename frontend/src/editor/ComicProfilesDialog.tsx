import {useEffect, useState} from 'react';
import {DeleteComicProfile, SaveComicProfile} from '../../wailsjs/go/main/App';
import {main} from '../../wailsjs/go/models';
import {ComicMediaRef} from './comicModel';
import {ComicPublishingProfile} from './comicPublishing';
import {artifactImageURL, blankProfile, formatEditorError, profileWire, toPublishingProfile} from './comicWire';

type Props = {
  // The saved profiles, as the bindings carry them.
  profiles: main.ComicProfile[];
  // An unsaved draft to open on — "Save as profile" from Book Details. Null
  // opens the first saved profile, or a blank one when none exist.
  seed: ComicPublishingProfile | null;
  onSaved: (profile: main.ComicProfile) => void;
  onDeleted: (id: string) => void;
  onPickImage: () => Promise<ComicMediaRef | null>;
  onClose: () => void;
};

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

// ProfileImage edits one image reference: the current image, or a note that
// none is set, and the buttons to choose, replace, or clear it.
function ProfileImage({label, value, picking, onPick, onClear}: {label: string; value: ComicMediaRef | null; picking: boolean; onPick: () => void; onClear: () => void}) {
  return (
    <div className="comic-field">
      <span>{label}</span>
      <div className="comic-profile-image">
        {value ? <img src={artifactImageURL(value)} alt="" className="comic-profile-thumb" /> : <span className="comic-profile-image-empty">No image</span>}
        <button type="button" onClick={onPick}>
          {picking ? 'Pick in the image list…' : value ? 'Replace…' : 'Choose…'}
        </button>
        {value ? (
          <button type="button" onClick={onClear}>Clear</button>
        ) : null}
      </div>
    </div>
  );
}

// ComicProfilesDialog manages the publishing profiles: a publisher, its
// creators, the series' recurring characters, and the book details its books
// start from. One profile is edited at a time. Switching, deleting, and
// closing over unsaved edits are all held until the profile is saved or
// reverted, so nothing typed here is lost by accident.
export function ComicProfilesDialog({profiles, seed, onSaved, onDeleted, onPickImage, onClose}: Props) {
  const [baseline, setBaseline] = useState<ComicPublishingProfile>(() => seed ?? (profiles[0] ? toPublishingProfile(profiles[0]) : blankProfile()));
  const [editing, setEditing] = useState<ComicPublishingProfile>(() => baseline);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [error, setError] = useState('');
  const [picking, setPicking] = useState('');
  // Closing over unsaved edits is held once: the first Escape, backdrop
  // click, or × asks, the second discards.
  const [discarding, setDiscarding] = useState(false);

  const dirty = !same(editing, baseline);
  const saved = profiles.some((profile) => profile.id === editing.id) && editing.id !== '';

  const requestClose = () => {
    if (dirty && !discarding) {
      setDiscarding(true);
      return;
    }
    onClose();
  };

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !picking && !saving) {
        event.preventDefault();
        requestClose();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [picking, saving, dirty, discarding, onClose]);

  const open = (profile: ComicPublishingProfile) => {
    setEditing(profile);
    setBaseline(profile);
    setError('');
    setDeleting(false);
    setDiscarding(false);
  };

  // Any edit disarms both two-step actions: a delete or a discard the user
  // armed, then kept typing, must ask again.
  const patch = (changes: Partial<ComicPublishingProfile>) => {
    setDeleting(false);
    setDiscarding(false);
    setEditing((current) => ({...current, ...changes}));
  };
  const patchBook = (changes: Partial<ComicPublishingProfile['book']>) => patch({book: {...editing.book, ...changes}});
  const patchPublisher = (changes: Partial<ComicPublishingProfile['publisher']>) => patch({publisher: {...editing.publisher, ...changes}});
  const patchCreator = (index: number, changes: Partial<ComicPublishingProfile['creators'][number]>) =>
    patch({creators: editing.creators.map((creator, at) => (at === index ? {...creator, ...changes} : creator))});
  const patchCharacter = (index: number, changes: Partial<ComicPublishingProfile['characters'][number]>) =>
    patch({characters: editing.characters.map((character, at) => (at === index ? {...character, ...changes} : character))});

  const pick = async (key: string, land: (ref: ComicMediaRef | null) => void) => {
    setPicking(key);
    setError('');
    try {
      land(await onPickImage());
    } finally {
      setPicking('');
    }
  };

  const save = async () => {
    setSaving(true);
    setError('');
    try {
      const result = await SaveComicProfile(profileWire(editing));
      open(toPublishingProfile(result));
      onSaved(result);
    } catch (caught) {
      setError(formatEditorError(caught));
    } finally {
      setSaving(false);
    }
  };

  const remove = async () => {
    if (!deleting) {
      setDeleting(true); // a second click confirms — no native confirm box
      return;
    }
    setSaving(true);
    setError('');
    try {
      await DeleteComicProfile(editing.id);
      onDeleted(editing.id);
      const rest = profiles.filter((profile) => profile.id !== editing.id);
      open(rest[0] ? toPublishingProfile(rest[0]) : blankProfile());
    } catch (caught) {
      setError(formatEditorError(caught));
      setDeleting(false);
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="comic-modal-backdrop comic-modal-above" role="dialog" aria-modal="true" aria-labelledby="comic-profiles-title" onClick={requestClose}>
      <form className="comic-modal comic-modal-profiles" onSubmit={(event) => {event.preventDefault(); void save();}} onClick={(event) => event.stopPropagation()}>
        <div className="comic-modal-head">
          <h3 id="comic-profiles-title">Publishing profiles</h3>
          <button type="button" className="comic-modal-close" onClick={requestClose} title={dirty && !discarding ? 'This profile has unsaved changes — click again to discard them' : 'Close'} aria-label="Close">×</button>
        </div>
        <div className="comic-modal-body">
          <div className="comic-modal-grid">
            <label className="comic-field" title={dirty ? 'Save or revert this profile before switching to another' : undefined}>
              <span>Profile</span>
              <select
                value={saved ? editing.id : ''}
                disabled={dirty || saving}
                onChange={(event) => {
                  const chosen = profiles.find((profile) => profile.id === event.target.value);
                  if (chosen) open(toPublishingProfile(chosen));
                }}
              >
                {!saved ? <option value="">{editing.id ? 'Save to keep this profile' : 'New profile'}</option> : null}
                {profiles.map((profile) => (
                  <option key={profile.id} value={profile.id}>{profile.name || 'Untitled profile'}</option>
                ))}
              </select>
            </label>
            <div className="comic-field">
              <span>&nbsp;</span>
              <button type="button" disabled={dirty || saving} onClick={() => open(blankProfile())}>New profile</button>
            </div>
          </div>
          <p className="hint">
            A profile is copied into each book, never linked: filling Book Details or building a page from it takes a copy, so editing a profile never changes a book that is already finished.
          </p>

          <div className="comic-profile-grid">
            <div className="comic-profile-column">
              <div className="comic-export-section">
                <strong>Profile</strong>
                <label className="comic-field">
                  <span>Name</span>
                  <input value={editing.name} onChange={(event) => patch({name: event.target.value})} placeholder="e.g. My imprint" />
                </label>
              </div>

              <div className="comic-export-section">
                <strong>Publisher</strong>
                <div className="comic-modal-grid">
                  <label className="comic-field">
                    <span>Name</span>
                    <input value={editing.publisher.name ?? ''} onChange={(event) => patchPublisher({name: event.target.value})} placeholder="Imprint or self-published" />
                  </label>
                  <label className="comic-field">
                    <span>Website</span>
                    <input value={editing.publisher.website ?? ''} onChange={(event) => patchPublisher({website: event.target.value})} placeholder="https://" />
                  </label>
                </div>
                <label className="comic-field">
                  <span>About the publisher</span>
                  <textarea rows={3} value={editing.publisher.about ?? ''} onChange={(event) => patchPublisher({about: event.target.value})} placeholder="A short description for an about-the-publisher page" />
                </label>
                <ProfileImage
                  label="Logo"
                  value={editing.publisher.logo ?? null}
                  picking={picking === 'logo'}
                  onPick={() => void pick('logo', (ref) => patchPublisher({logo: ref}))}
                  onClear={() => patchPublisher({logo: null})}
                />
              </div>

              <div className="comic-export-section">
                <strong>Book details</strong>
                <p className="hint">What every book of this profile starts from. The title, description, ISBN, and date stay each book’s own.</p>
                <div className="comic-modal-grid">
                  <label className="comic-field">
                    <span>Series</span>
                    <input value={editing.book.series ?? ''} onChange={(event) => patchBook({series: event.target.value})} placeholder="Optional" />
                  </label>
                  <label className="comic-field">
                    <span>Language (BCP 47)</span>
                    <input value={editing.book.language ?? ''} onChange={(event) => patchBook({language: event.target.value})} placeholder="en" />
                  </label>
                  <label className="comic-field">
                    <span>Reading direction</span>
                    <select value={editing.book.readingDirection ?? ''} onChange={(event) => patchBook({readingDirection: event.target.value})}>
                      <option value="">Leave each book’s own</option>
                      <option value="ltr">Left to right</option>
                      <option value="rtl">Right to left (manga)</option>
                    </select>
                  </label>
                  <label className="comic-field">
                    <span>Age range</span>
                    <input value={editing.book.ageRange ?? ''} onChange={(event) => patchBook({ageRange: event.target.value})} placeholder="Everyone, Teen…" />
                  </label>
                </div>
                <label className="comic-field" title="Write {year} where each book’s own year belongs — it is filled in when the profile is applied">
                  <span>Copyright</span>
                  <input
                    value={editing.book.copyright ?? ''}
                    onChange={(event) => patchBook({copyright: event.target.value})}
                    placeholder="© {year} Name"
                  />
                </label>
                <div className="comic-modal-grid">
                  <label className="comic-field">
                    <span>Keywords</span>
                    <input value={editing.book.keywords ?? ''} onChange={(event) => patchBook({keywords: event.target.value})} placeholder="comma-separated" />
                  </label>
                  <label className="comic-field">
                    <span>AI content note</span>
                    <input value={editing.book.aiContent ?? ''} onChange={(event) => patchBook({aiContent: event.target.value})} placeholder="Optional disclosure" />
                  </label>
                </div>
              </div>
            </div>

            <div className="comic-profile-column">
              <div className="comic-export-section">
                <strong>Creators</strong>
                {editing.creators.map((creator, index) => (
                  <div className="comic-profile-row" key={index}>
                    <div className="comic-profile-row-head">
                      <span>{creator.name.trim() || 'New creator'}</span>
                      <button type="button" className="comic-danger" onClick={() => patch({creators: editing.creators.filter((_, at) => at !== index)})}>Remove</button>
                    </div>
                    <div className="comic-modal-grid">
                      <label className="comic-field">
                        <span>Name</span>
                        <input value={creator.name} onChange={(event) => patchCreator(index, {name: event.target.value})} placeholder="First Last" />
                      </label>
                      <label className="comic-field">
                        <span>Role</span>
                        <select value={creator.role ?? 'author'} onChange={(event) => patchCreator(index, {role: event.target.value})}>
                          <option value="author">Author</option>
                          <option value="illustrator">Illustrator</option>
                          <option value="both">Author and illustrator</option>
                        </select>
                      </label>
                    </div>
                    <label className="comic-field">
                      <span>Biography</span>
                      <textarea rows={3} value={creator.bio ?? ''} onChange={(event) => patchCreator(index, {bio: event.target.value})} placeholder="For the about-the-creator page" />
                    </label>
                    <div className="comic-modal-grid">
                      <label className="comic-field">
                        <span>Website</span>
                        <input value={creator.website ?? ''} onChange={(event) => patchCreator(index, {website: event.target.value})} placeholder="https://" />
                      </label>
                      <ProfileImage
                        label="Portrait"
                        value={creator.portrait ?? null}
                        picking={picking === `creator:${index}`}
                        onPick={() => void pick(`creator:${index}`, (ref) => patchCreator(index, {portrait: ref}))}
                        onClear={() => patchCreator(index, {portrait: null})}
                      />
                    </div>
                  </div>
                ))}
                <button type="button" onClick={() => patch({creators: [...editing.creators, {id: '', name: '', role: 'author', bio: '', website: '', portrait: null}]})}>Add creator</button>
              </div>

              <div className="comic-export-section">
                <strong>Characters</strong>
                <p className="hint">The series’ recurring characters, for character-introduction pages.</p>
                {editing.characters.map((character, index) => (
                  <div className="comic-profile-row" key={index}>
                    <div className="comic-profile-row-head">
                      <span>{character.name.trim() || 'New character'}</span>
                      <button type="button" className="comic-danger" onClick={() => patch({characters: editing.characters.filter((_, at) => at !== index)})}>Remove</button>
                    </div>
                    <div className="comic-modal-grid">
                      <label className="comic-field">
                        <span>Name</span>
                        <input value={character.name} onChange={(event) => patchCharacter(index, {name: event.target.value})} placeholder="Character’s name" />
                      </label>
                      <ProfileImage
                        label="Portrait"
                        value={character.portrait ?? null}
                        picking={picking === `character:${index}`}
                        onPick={() => void pick(`character:${index}`, (ref) => patchCharacter(index, {portrait: ref}))}
                        onClear={() => patchCharacter(index, {portrait: null})}
                      />
                    </div>
                    <label className="comic-field">
                      <span>Description</span>
                      <textarea rows={2} value={character.bio ?? ''} onChange={(event) => patchCharacter(index, {bio: event.target.value})} placeholder="Who this character is" />
                    </label>
                  </div>
                ))}
                <button type="button" onClick={() => patch({characters: [...editing.characters, {id: '', name: '', bio: '', portrait: null}]})}>Add character</button>
              </div>
            </div>
          </div>

          {error ? <div className="editor-error">{error}</div> : null}
          {discarding ? (
            <p className="comic-field-note">This profile has unsaved changes — close again to discard them, or Save.</p>
          ) : dirty ? (
            <p className="comic-field-note">This profile has unsaved changes.</p>
          ) : null}
        </div>
        <div className="comic-modal-foot">
          {saved ? (
            <button type="button" className="comic-danger" disabled={saving || dirty} title={dirty ? 'Save or revert before deleting' : undefined} onClick={() => void remove()}>
              {deleting ? 'Click again to delete' : 'Delete profile'}
            </button>
          ) : null}
          <span className="comic-toolbar-spacer" />
          <button type="button" disabled={!dirty || saving} onClick={() => open(baseline)}>Revert</button>
          <button type="submit" className="editor-generate" disabled={saving || (!dirty && saved)}>
            {saving ? 'Saving…' : editing.id ? 'Save profile' : 'Save new profile'}
          </button>
        </div>
      </form>
    </div>
  );
}

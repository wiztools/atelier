import {useEffect, useMemo, useRef, useState} from 'react';
import {main} from '../../wailsjs/go/models';
import {InfoHint} from '../ui/Hints';
import {
  ComicDoc,
  ComicPublication,
  ComicReadingDirection,
  comicDateValid,
  comicDefaultLanguage,
  comicDefaultName,
  comicISBNValid,
  comicReadingLTR,
  comicReadingRTL,
} from './comicModel';
import {comicCopyrightSuggestion, comicProfileDetails, comicProfileYear, comicTypeSymbols} from './comicPublishing';
import {toPublishingProfile} from './comicWire';

type Props = {
  doc: ComicDoc;
  // The saved publishing profiles, as the bindings carry them.
  profiles: main.ComicProfile[];
  // True while another dialog (the profile manager, the image picker) is
  // open above this one: Escape belongs to that dialog.
  covered?: boolean;
  onSave: (name: string, publication: ComicPublication) => void;
  // onPatch lands a profile's own fields on the book without closing the
  // dialog — only those fields, so whatever else was typed here is still
  // unapplied until Apply, and still discarded by Cancel.
  onPatch?: (details: Partial<ComicPublication>) => void;
  onSaveAsProfile: () => void;
  onManageProfiles: () => void;
  onClose: () => void;
};

const languagePattern = /^[a-z]{2,3}(-[a-z0-9]{2,8})*$/;

export function ComicDetailsDialog({doc, profiles, covered, onSave, onPatch, onSaveAsProfile, onManageProfiles, onClose}: Props) {
  const [title, setTitle] = useState(doc.name === comicDefaultName ? '' : doc.name);
  const [pub, setPub] = useState<ComicPublication>({...doc.publication});
  const [profileID, setProfileID] = useState('');
  // The selection falls back to the first profile, so a list that changes
  // under this dialog (a profile saved from the manager above it) never
  // leaves the select on a value it does not show.
  const selectedProfile = profiles.find((profile) => profile.id === profileID) ?? profiles[0] ?? null;

  // Fill in from a profile: a copy of its details lands on the book — as its
  // own undoable edit, resolved against the book as it stands — and in the
  // fields, so the result can be looked over before Apply. A field the
  // profile leaves empty keeps what the book already says.
  const fillFromProfile = () => {
    if (!selectedProfile) return;
    const details = comicProfileDetails(toPublishingProfile(selectedProfile), comicProfileYear(doc, new Date()));
    setPub((current) => ({...current, ...details}));
    onPatch?.(details);
  };

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !covered) {
        event.preventDefault();
        onClose();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [covered, onClose]);

  const setField = <K extends keyof ComicPublication>(key: K, value: ComicPublication[K]) => {
    setPub((prev) => ({...prev, [key]: value}));
  };

  // The copyright line the dialog offers to fill in, from the credits and
  // the date as they stand in the form — and the typed stand-ins "(c)",
  // "(r)", "(tm)" turned into their marks as they are typed, since few
  // people know ⌥G types ©.
  const copyrightInput = useRef<HTMLInputElement>(null);
  const copyrightSuggestion = useMemo(
    () => comicCopyrightSuggestion(pub, new Date()),
    [pub.author, pub.illustrator, pub.publicationDate],
  );
  const typeCopyright = (input: HTMLInputElement) => {
    const typed = comicTypeSymbols(input.value, input.selectionStart ?? input.value.length);
    setField('copyright', typed.value);
    if (typed.value !== input.value) {
      requestAnimationFrame(() => {
        if (document.activeElement === copyrightInput.current) copyrightInput.current?.setSelectionRange(typed.caret, typed.caret);
      });
    }
  };
  const fillCopyright = () => {
    setField('copyright', copyrightSuggestion);
    copyrightInput.current?.focus();
  };

  const errors = useMemo(() => {
    const errs: Partial<Record<'title' | 'author' | 'isbn' | 'publicationDate' | 'language', string>> = {};
    if (!title.trim()) {
      errs.title = 'Required for bookstore exports';
    }
    if (!pub.author.trim()) {
      errs.author = 'Required for bookstore exports';
    }
    if (pub.isbn.trim() && !comicISBNValid(pub.isbn)) {
      errs.isbn = 'Check digit does not match an ISBN-10 or ISBN-13';
    }
    if (pub.publicationDate.trim() && !comicDateValid(pub.publicationDate)) {
      errs.publicationDate = 'Use YYYY, YYYY-MM, or YYYY-MM-DD';
    }
    const lang = (pub.language.trim() || comicDefaultLanguage).toLowerCase();
    if (!languagePattern.test(lang)) {
      errs.language = 'Use a BCP 47 tag such as "en" or "ja" or "pt-BR"';
    }
    return errs;
  }, [title, pub]);

  const handleSubmit = (event: React.FormEvent) => {
    event.preventDefault();
    onSave(title.trim() || comicDefaultName, {
      ...pub,
      language: (pub.language.trim() || comicDefaultLanguage).toLowerCase(),
      readingDirection: pub.readingDirection === comicReadingRTL ? comicReadingRTL : comicReadingLTR,
    });
    onClose();
  };

  return (
    <div className="comic-modal-backdrop" role="dialog" aria-modal="true" aria-labelledby="comic-details-title" onClick={onClose}>
      <form className="comic-modal" onSubmit={handleSubmit} onClick={(event) => event.stopPropagation()}>
        <div className="comic-modal-head">
          <h3 id="comic-details-title">Book Details</h3>
          <button type="button" className="comic-modal-close" onClick={onClose} aria-label="Close">×</button>
        </div>
        <div className="comic-modal-body">
          <p className="hint">
            Metadata is saved with the comic and embedded into EPUB 3, PDF, and CBZ (ComicInfo.xml) exports. You can always save a draft without filling every field; bookstore exports check required fields before packaging.
          </p>

          <div className="comic-modal-grid">
            <div className="comic-field">
              <div className="field-label-row">
                <label htmlFor="comic-profile">Fill from a publishing profile</label>
                <InfoHint label="Copied, never linked" text="Filling from a profile copies its details into this book. Later edits to the profile never change a book that is already finished." />
              </div>
              <div className="comic-folder-row">
                <select id="comic-profile" value={selectedProfile?.id ?? ''} onChange={(event) => setProfileID(event.target.value)}>
                  {profiles.length === 0 ? <option value="">No profiles yet</option> : null}
                  {profiles.map((profile) => (
                    <option key={profile.id} value={profile.id}>{profile.name || 'Untitled profile'}</option>
                  ))}
                </select>
                <button type="button" disabled={!selectedProfile} onClick={fillFromProfile} title="Copy the profile’s details into this book now — the fields below show the result. A field the profile leaves empty keeps this book’s own value">Fill in</button>
              </div>
            </div>
            <div className="comic-field">
              <span>&nbsp;</span>
              <div className="comic-folder-row">
                <button type="button" onClick={onSaveAsProfile} title="Keep these details as a profile to fill into your next book">Save as profile…</button>
                <button type="button" onClick={onManageProfiles} title="Edit your profiles — publisher, creators, characters, and the details each book starts from">Manage…</button>
              </div>
            </div>
          </div>

          <div className="comic-modal-grid">
            <label className="comic-field">
              <span>Title *</span>
              <input value={title} onChange={(e) => setTitle(e.target.value)} placeholder="e.g. Starlight Runner" />
              {errors.title ? <span className="comic-field-note">{errors.title}</span> : null}
            </label>
            <label className="comic-field">
              <span>Subtitle</span>
              <input value={pub.subtitle} onChange={(e) => setField('subtitle', e.target.value)} placeholder="e.g. Issue One" />
            </label>

            <div className="comic-field">
              <div className="field-label-row">
                <label htmlFor="comic-author">Author / Writer *</label>
                <InfoHint
                  label="Several authors"
                  text="For more than one writer, separate the names with commas, as in 'Ada Lovelace, Grace Hopper'. The EPUB export lists each name as its own author; the PDF and CBZ exports keep the names as typed. Write each name as First Last — the EPUB would split 'Lovelace, Ada' into two authors."
                />
              </div>
              <input
                id="comic-author"
                value={pub.author}
                onChange={(e) => setField('author', e.target.value)}
                placeholder="Creator name"
              />
              {errors.author ? <span className="comic-field-note">{errors.author}</span> : null}
            </div>
            <div className="comic-field">
              <div className="field-label-row">
                <label htmlFor="comic-illustrator">Illustrator / Artist</label>
                <InfoHint
                  label="Several illustrators"
                  text="For more than one illustrator, separate the names with commas, as in 'Quentin Blake, Posy Simmonds'. The EPUB export lists each name separately; the CBZ export keeps the names as typed."
                />
              </div>
              <input
                id="comic-illustrator"
                value={pub.illustrator}
                onChange={(e) => setField('illustrator', e.target.value)}
                placeholder="Optional"
              />
            </div>

            <label className="comic-field">
              <span>Publisher</span>
              <input value={pub.publisher} onChange={(e) => setField('publisher', e.target.value)} placeholder="Imprint or self-published" />
            </label>
            <label className="comic-field">
              <span>Reading Direction</span>
              <select
                value={pub.readingDirection}
                onChange={(e) => setField('readingDirection', e.target.value as ComicReadingDirection)}
              >
                <option value="ltr">Left to Right (Western comics)</option>
                <option value="rtl">Right to Left (Manga)</option>
              </select>
            </label>

            <label className="comic-field">
              <span>Series</span>
              <input value={pub.series} onChange={(e) => setField('series', e.target.value)} placeholder="Optional series name" />
            </label>
            <label className="comic-field">
              <span>Series Number</span>
              <input value={pub.seriesNumber} onChange={(e) => setField('seriesNumber', e.target.value)} placeholder="e.g. 1" />
            </label>

            <label className="comic-field">
              <span>Language (BCP 47)</span>
              <input value={pub.language} onChange={(e) => setField('language', e.target.value)} placeholder="en" />
              {errors.language ? <span className="comic-field-err">{errors.language}</span> : null}
            </label>
            <label className="comic-field">
              <span>Publication Date</span>
              <input value={pub.publicationDate} onChange={(e) => setField('publicationDate', e.target.value)} placeholder="YYYY-MM-DD" />
              {errors.publicationDate ? <span className="comic-field-err">{errors.publicationDate}</span> : null}
            </label>

            <label className="comic-field">
              <span>ISBN (10 or 13)</span>
              <input value={pub.isbn} onChange={(e) => setField('isbn', e.target.value)} placeholder="Optional, e.g. 978-0-306-40615-7" />
              {errors.isbn ? <span className="comic-field-err">{errors.isbn}</span> : null}
            </label>
            <label className="comic-field">
              <span>Age Rating</span>
              <input value={pub.ageRange} onChange={(e) => setField('ageRange', e.target.value)} placeholder="Everyone, Teen, Mature, Adult" />
            </label>

            <div className="comic-field">
              <div className="field-label-row">
                <label htmlFor="comic-copyright">Copyright</label>
                <InfoHint
                  label="Typing ©"
                  text="Type (c) for ©, (r) for ®, or (tm) for ™ — the field turns them into the marks. On a Mac, ⌥G types © directly. Fill from credits writes the line from the authors, illustrators, and publication date above."
                />
                {copyrightSuggestion && pub.copyright.trim() !== copyrightSuggestion ? (
                  <button
                    type="button"
                    className="comic-field-fill"
                    onClick={fillCopyright}
                    title={`Write “${copyrightSuggestion}” here`}
                  >
                    Fill from credits
                  </button>
                ) : null}
              </div>
              <input
                id="comic-copyright"
                ref={copyrightInput}
                value={pub.copyright}
                onChange={(e) => typeCopyright(e.target)}
                placeholder={copyrightSuggestion || '© 2026 Author Name'}
              />
            </div>
            <label className="comic-field">
              <span>Keywords (comma-separated)</span>
              <input value={pub.keywords} onChange={(e) => setField('keywords', e.target.value)} placeholder="sci-fi, adventure, graphic novel" />
            </label>
          </div>

          <label className="comic-field">
            <span>Description / Blurb</span>
            <textarea rows={3} value={pub.description} onChange={(e) => setField('description', e.target.value)} placeholder="Short bookstore synopsis" />
          </label>

          <label className="comic-field">
            <span>AI Content Declaration</span>
            <input
              value={pub.aiContent}
              onChange={(e) => setField('aiContent', e.target.value)}
              placeholder="Optional disclosure (written to EPUB rights & CBZ notes)"
            />
          </label>
        </div>
        <div className="comic-modal-foot">
          <button type="button" onClick={onClose}>Cancel</button>
          <button type="submit" className="editor-generate">Apply details</button>
        </div>
      </form>
    </div>
  );
}

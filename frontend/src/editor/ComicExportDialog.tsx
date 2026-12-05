import {useEffect, useMemo, useState} from 'react';
import {
  CancelComicExport,
  ChooseComicExportFolder,
  ListComicCoverPresets,
  RevealFile,
} from '../../wailsjs/go/main/App';
import {main} from '../../wailsjs/go/models';
import {
  ComicDoc,
  comicCoverIndex,
  comicExportProblems,
  comicRoleFrontCover,
} from './comicModel';

export type ComicPublishOptions = {
  formats: string[];
  outputDir: string;
  baseName: string;
  overwrite: boolean;
  longEdge: number;
  jpegQuality: number;
  coverPreset: string;
  coverFormat: 'jpeg' | 'png';
  allowUpscale: boolean;
  pageFormat: 'jpeg' | 'png';
  includeCover: boolean;
  // True leaves each story page's lettering out of the EPUB's image
  // descriptions (the dialog's checkbox is "include", the request's "omit").
  omitTranscripts: boolean;
};

type Props = {
  doc: ComicDoc;
  activeOp: main.ComicExportOperation | null;
  busy: boolean;
  error: string;
  onOpenDetails: () => void;
  onStart: (options: ComicPublishOptions) => void;
  onClose: () => void;
};

const FORMAT_ITEMS: Array<{id: string; label: string; hint: string}> = [
  {id: 'epub', label: 'EPUB 3 (Fixed-Layout)', hint: 'Amazon Kindle, Apple Books, Google Play Books, Kobo, standard e-readers'},
  {id: 'pdf', label: 'Digital PDF', hint: 'Vector lettering with embedded Comic Neue font and metadata'},
  {id: 'cbz', label: 'CBZ Archive', hint: 'Numbered page images + ComicInfo.xml for comic readers'},
  {id: 'pages', label: 'Page Images Folder', hint: 'Individual numbered JPEG or PNG page files'},
  {id: 'cover', label: 'Store Cover Image', hint: 'Front cover sized to a bookstore preset'},
  {id: 'metadata', label: 'Submission Files', hint: 'Beside the book: its bookstore metadata (JSON), a description sheet (Markdown), and a validation report'},
];

const LAST_DIR_KEY = 'atelier.comicExport.lastDir';

function formatBytes(bytes: number): string {
  if (!bytes || bytes < 1024) return `${bytes || 0} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
}

export function ComicExportDialog({doc, activeOp, busy, error, onOpenDetails, onStart, onClose}: Props) {
  const [formats, setFormats] = useState<string[]>(['epub', 'pdf']);
  const [outputDir, setOutputDir] = useState(() => {
    try {
      return window.localStorage.getItem(LAST_DIR_KEY) || '';
    } catch {
      return '';
    }
  });
  const [baseName, setBaseName] = useState(() =>
    (doc.name || 'comic').trim().toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'comic',
  );
  const [overwrite, setOverwrite] = useState(false);
  const [longEdge, setLongEdge] = useState(2560);
  const [jpegQuality, setJpegQuality] = useState(90);
  const [coverPreset, setCoverPreset] = useState('amazon-kindle');
  const [coverFormat, setCoverFormat] = useState<'jpeg' | 'png'>('jpeg');
  const [allowUpscale, setAllowUpscale] = useState(false);
  const [pageFormat, setPageFormat] = useState<'jpeg' | 'png'>('jpeg');
  const [includeCover, setIncludeCover] = useState(true);
  // A story page's lettering rides into the EPUB's image descriptions
  // unless the user turns it off.
  const [transcripts, setTranscripts] = useState(true);
  const [presets, setPresets] = useState<main.ComicCoverPreset[]>([]);

  useEffect(() => {
    ListComicCoverPresets()
      .then((list) => setPresets(Array.isArray(list) ? list : []))
      .catch(() => setPresets([]));
  }, []);

  const isRunning = Boolean(
    busy ||
      (activeOp &&
        (activeOp.status === 'awaiting-pages' || activeOp.status === 'packaging' || activeOp.status === 'publishing')),
  );

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !isRunning) {
        event.preventDefault();
        onClose();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [isRunning, onClose]);

  const toggleFormat = (id: string) => {
    setFormats((prev) => (prev.includes(id) ? prev.filter((item) => item !== id) : [...prev, id]));
  };

  const chooseFolder = async () => {
    try {
      const picked = await ChooseComicExportFolder(outputDir);
      if (picked) {
        setOutputDir(picked);
        try {
          window.localStorage.setItem(LAST_DIR_KEY, picked);
        } catch {
          // ignore storage failure
        }
      }
    } catch {
      // cancelled or unavailable
    }
  };

  const preflight = useMemo(() => {
    const base = comicExportProblems(doc);
    const problems = [...base.problems];
    if (formats.length === 0) {
      problems.push('choose at least one export format');
    }
    if (!outputDir.trim()) {
      problems.push('choose an output folder');
    }
    if (formats.includes('cover') && comicCoverIndex(doc, comicRoleFrontCover) < 0) {
      problems.push('the cover export needs a page marked as the front cover (set it in the Page inspector)');
    }
    return {problems, warnings: base.warnings};
  }, [doc, formats, outputDir]);

  const selectedPreset = presets.find((p) => p.name === coverPreset);
  const needsRaster = formats.includes('epub') || formats.includes('cbz') || formats.includes('pages');

  const handleSubmit = (event: React.FormEvent) => {
    event.preventDefault();
    if (isRunning || preflight.problems.length > 0) return;
    onStart({
      formats,
      outputDir: outputDir.trim(),
      baseName: baseName.trim(),
      overwrite,
      longEdge,
      jpegQuality,
      coverPreset,
      coverFormat,
      allowUpscale,
      pageFormat,
      includeCover,
      omitTranscripts: !transcripts,
    });
  };

  const progressPct =
    activeOp && activeOp.total > 0 ? Math.min(100, Math.round((activeOp.done / activeOp.total) * 100)) : 0;

  return (
    <div
      className="comic-modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="comic-export-title"
      onClick={() => {
        if (!isRunning) onClose();
      }}
    >
      <form className="comic-modal comic-modal-wide" onSubmit={handleSubmit} onClick={(e) => e.stopPropagation()}>
        <div className="comic-modal-head">
          <h3 id="comic-export-title">Publish &amp; Export Comic</h3>
          {!isRunning ? (
            <button type="button" className="comic-modal-close" onClick={onClose} aria-label="Close">×</button>
          ) : null}
        </div>

        <div className="comic-modal-body">
          {preflight.problems.length > 0 ? (
            <div className="comic-export-box comic-export-errors">
              <div className="comic-export-box-head">
                <strong>Before exporting</strong>
                <button type="button" onClick={onOpenDetails}>Edit Book Details…</button>
              </div>
              <ul>
                {preflight.problems.map((item, index) => (
                  <li key={index}>{item}</li>
                ))}
              </ul>
            </div>
          ) : null}

          {preflight.warnings.length > 0 ? (
            <div className="comic-export-box comic-export-warnings">
              <strong>Notes</strong>
              <ul>
                {preflight.warnings.map((item, index) => (
                  <li key={index}>{item}</li>
                ))}
              </ul>
            </div>
          ) : null}

          <div className="comic-export-section">
            <strong>Formats</strong>
            <div className="comic-format-list">
              {FORMAT_ITEMS.map((item) => (
                <label key={item.id} className="comic-check-row">
                  <input
                    type="checkbox"
                    checked={formats.includes(item.id)}
                    disabled={isRunning}
                    onChange={() => toggleFormat(item.id)}
                  />
                  <span>
                    <span className="comic-check-label">{item.label}</span>
                    <span className="comic-check-hint">{item.hint}</span>
                  </span>
                </label>
              ))}
            </div>
          </div>

          {formats.includes('epub') ? (
            <label className="comic-check-inline" title="The words a screen reader would otherwise miss on a page that is one image. Your own alt text on a page always comes first; this adds what the lettering says">
              <input
                type="checkbox"
                checked={transcripts}
                disabled={isRunning}
                onChange={(e) => setTranscripts(e.target.checked)}
              />
              <span>Read the lettering to screen readers — append each story page’s dialogue, captions, and sound effects, as typed, to the EPUB’s image descriptions</span>
            </label>
          ) : null}

          <div className="comic-modal-grid">
            <div className="comic-field">
              <span>Output Folder</span>
              <div className="comic-folder-row">
                <input
                  value={outputDir}
                  disabled={isRunning}
                  onChange={(e) => setOutputDir(e.target.value)}
                  placeholder="Choose where files will be saved…"
                />
                <button type="button" disabled={isRunning} onClick={() => void chooseFolder()}>
                  Choose…
                </button>
              </div>
            </div>

            <label className="comic-field">
              <span>File Name Stem</span>
              <input
                value={baseName}
                disabled={isRunning}
                onChange={(e) => setBaseName(e.target.value)}
                placeholder="comic"
              />
            </label>
          </div>

          {needsRaster ? (
            <div className="comic-modal-grid">
              <label className="comic-field">
                <span>Page Resolution (long edge px)</span>
                <select
                  value={longEdge}
                  disabled={isRunning}
                  onChange={(e) => setLongEdge(Number(e.target.value))}
                >
                  <option value={1600}>1600 px (compact web/mobile)</option>
                  <option value={2048}>2048 px (standard tablet)</option>
                  <option value={2560}>2560 px (high-DPI / Retina — recommended)</option>
                  <option value={3200}>3200 px (archive / large tablets)</option>
                </select>
              </label>

              <label className="comic-field">
                <span>JPEG Quality ({jpegQuality}%)</span>
                <input
                  type="range"
                  min={60}
                  max={100}
                  step={1}
                  disabled={isRunning}
                  value={jpegQuality}
                  onChange={(e) => setJpegQuality(Number(e.target.value))}
                />
              </label>
            </div>
          ) : null}

          {formats.includes('pages') ? (
            <div className="comic-modal-grid">
              <label className="comic-field">
                <span>Page Image Format</span>
                <select
                  value={pageFormat}
                  disabled={isRunning}
                  onChange={(e) => setPageFormat(e.target.value === 'png' ? 'png' : 'jpeg')}
                >
                  <option value="jpeg">JPEG</option>
                  <option value="png">PNG (lossless)</option>
                </select>
              </label>
              <label className="comic-check-inline">
                <input
                  type="checkbox"
                  checked={includeCover}
                  disabled={isRunning}
                  onChange={(e) => setIncludeCover(e.target.checked)}
                />
                <span>Include front cover in page images folder</span>
              </label>
            </div>
          ) : null}

          {formats.includes('cover') ? (
            <div className="comic-export-section">
              <div className="comic-modal-grid">
                <label className="comic-field">
                  <span>Cover Preset</span>
                  <select
                    value={coverPreset}
                    disabled={isRunning}
                    onChange={(e) => setCoverPreset(e.target.value)}
                  >
                    {(presets.length > 0
                      ? presets
                      : [
                          {name: 'original', label: 'Original — cover page shape', width: 0, height: 0, note: ''},
                          {name: 'amazon-kindle', label: 'Amazon Kindle — 1600 × 2560', width: 1600, height: 2560, note: ''},
                          {name: 'apple-books', label: 'Apple Books — 1400 × 2100', width: 1400, height: 2100, note: ''},
                          {name: 'kobo', label: 'Kobo — 1600 × 2400', width: 1600, height: 2400, note: ''},
                        ]
                    ).map((preset) => (
                      <option key={preset.name} value={preset.name}>
                        {preset.label}
                      </option>
                    ))}
                  </select>
                  {selectedPreset?.note ? <span className="hint">{selectedPreset.note}</span> : null}
                </label>

                <label className="comic-field">
                  <span>Cover Format</span>
                  <select
                    value={coverFormat}
                    disabled={isRunning}
                    onChange={(e) => setCoverFormat(e.target.value === 'png' ? 'png' : 'jpeg')}
                  >
                    <option value="jpeg">JPEG</option>
                    <option value="png">PNG</option>
                  </select>
                </label>
              </div>
              <label className="comic-check-inline">
                <input
                  type="checkbox"
                  checked={allowUpscale}
                  disabled={isRunning}
                  onChange={(e) => setAllowUpscale(e.target.checked)}
                />
                <span>Allow enlarging the cover art if it is smaller than the preset</span>
              </label>
            </div>
          ) : null}

          <label className="comic-check-inline">
            <input
              type="checkbox"
              checked={overwrite}
              disabled={isRunning}
              onChange={(e) => setOverwrite(e.target.checked)}
            />
            <span>Replace existing files of the same name in the output folder</span>
          </label>

          {error ? <div className="editor-error">{error}</div> : null}

          {activeOp ? (
            <div className="comic-export-status">
              <div className="comic-export-status-head">
                <strong>
                  {activeOp.status === 'awaiting-pages'
                    ? `Rasterizing pages (${activeOp.received}/${activeOp.expected})…`
                    : activeOp.status === 'packaging'
                      ? `Packaging ${activeOp.stage.toUpperCase()} (${activeOp.done}/${activeOp.total})…`
                      : activeOp.status === 'publishing'
                        ? 'Moving finished files into folder…'
                        : activeOp.status === 'completed'
                          ? 'Export complete'
                          : activeOp.status === 'cancelled'
                            ? 'Export cancelled'
                            : 'Export failed'}
                </strong>
                {isRunning ? (
                  <button
                    type="button"
                    className="comic-danger"
                    onClick={() => void CancelComicExport(activeOp.id)}
                  >
                    Cancel export
                  </button>
                ) : null}
              </div>
              {isRunning ? (
                <div className="comic-progress-track">
                  <div className="comic-progress-fill" style={{width: `${progressPct}%`}} />
                </div>
              ) : null}
              {activeOp.error ? <div className="editor-error">{activeOp.error}</div> : null}
              {activeOp.validation && activeOp.validation.length > 0 ? (
                <ul className="comic-validation-list">
                  {activeOp.validation.map((line, index) => (
                    <li key={index}>✓ {line}</li>
                  ))}
                </ul>
              ) : null}
              {activeOp.files && activeOp.files.length > 0 ? (
                <ul className="comic-published-files">
                  {activeOp.files.map((file) => (
                    <li key={file.path}>
                      <span className="comic-published-kind">{file.kind.toUpperCase()}</span>
                      <span className="comic-published-path" title={file.path}>
                        {file.path.split(/[\\/]/).pop()}
                      </span>
                      <span className="comic-published-size">{formatBytes(file.bytes)}</span>
                      <button type="button" onClick={() => void RevealFile(file.path)}>
                        Reveal
                      </button>
                    </li>
                  ))}
                </ul>
              ) : null}
            </div>
          ) : null}
        </div>

        <div className="comic-modal-foot">
          <button type="button" disabled={isRunning} onClick={onClose}>
            Close
          </button>
          <button
            type="submit"
            className="editor-generate"
            disabled={isRunning || preflight.problems.length > 0}
          >
            {isRunning ? 'Exporting…' : 'Save & Export'}
          </button>
        </div>
      </form>
    </div>
  );
}

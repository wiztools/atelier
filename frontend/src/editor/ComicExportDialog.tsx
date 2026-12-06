import {useEffect, useMemo, useState} from 'react';
import {
  CancelComicExport,
  ChooseComicExportFolder,
  DefaultDocumentPaperSize,
  ListComicCoverPresets,
  PlanComicPrint,
  RevealFile,
} from '../../wailsjs/go/main/App';
import {InfoHint} from '../ui/Hints';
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
  // The Print PDF settings; null when that format is unticked.
  print: main.ComicPrintSettings | null;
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
  {id: 'print', label: 'Print PDF', hint: 'Booklets and single pages for a desk printer, or a print-shop file with bleed and crop marks'},
  {id: 'cbz', label: 'CBZ Archive', hint: 'Numbered page images + ComicInfo.xml for comic readers'},
  {id: 'pages', label: 'Page Images Folder', hint: 'Individual numbered JPEG or PNG page files'},
  {id: 'cover', label: 'Store Cover Image', hint: 'Front cover sized to a bookstore preset'},
  {id: 'metadata', label: 'Submission Files', hint: 'Beside the book: its bookstore metadata (JSON), a description sheet (Markdown), and a validation report'},
];

const LAST_DIR_KEY = 'atelier.comicExport.lastDir';
const PRINT_KEY = 'atelier.comicExport.print';

const PAPER_OPTIONS: Array<[string, string]> = [
  ['letter', 'US Letter'],
  ['a4', 'A4'],
  ['tabloid', 'Tabloid (11 × 17″)'],
  ['a3', 'A3'],
];
const BLEED_OPTIONS: Array<[string, string]> = [
  ['none', 'None'],
  ['eighth-inch', '⅛″ (3.175 mm)'],
  ['3mm', '3 mm'],
];
const DUPLEX_OPTIONS: Array<[string, string]> = [
  ['auto', 'auto'],
  ['manual', 'manual'],
  ['single-sided', 'single-sided'],
];
const FIT_OPTIONS: Array<[string, string]> = [
  ['fit', 'fit'],
  ['fill', 'fill'],
  ['actual', 'actual'],
];
const LAYOUT_OPTIONS: Array<[string, string]> = [
  ['booklet', 'Booklet'],
  ['single', 'Single pages'],
  ['shop', 'Print shop'],
];

function defaultPrintSettings(paper: string): main.ComicPrintSettings {
  return main.ComicPrintSettings.createFrom({
    layout: 'booklet',
    duplex: 'auto',
    paper,
    fit: 'fit',
    marginInches: 0.25,
    reverseBacks: false,
    rotateBacks: false,
    bleed: 'eighth-inch',
    cropMarks: true,
    separateCover: false,
    blankInsideCovers: false,
  });
}

// Whether the inside covers can print anything to keep blank: not on one side
// of the paper, and not in a separate cover file, whose insides are blank.
function insideCoversApply(settings: main.ComicPrintSettings): boolean {
  if (settings.layout === 'shop') return !settings.separateCover;
  return settings.duplex !== 'single-sided';
}

// The remembered settings, read fail-soft; null when nothing usable is stored.
function readRememberedPrint(): main.ComicPrintSettings | null {
  try {
    const raw = window.localStorage.getItem(PRINT_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object') return null;
    const base = defaultPrintSettings('letter');
    const pick = (value: unknown, options: Array<[string, string]>, fallback: string) =>
      options.some(([id]) => id === value) ? (value as string) : fallback;
    const flag = (value: unknown, fallback: boolean) => (typeof value === 'boolean' ? value : fallback);
    const margin = typeof parsed.marginInches === 'number' && Number.isFinite(parsed.marginInches)
      ? Math.min(0.5, Math.max(0, parsed.marginInches))
      : base.marginInches;
    const settings = main.ComicPrintSettings.createFrom({
      layout: pick(parsed.layout, LAYOUT_OPTIONS, base.layout),
      duplex: pick(parsed.duplex, DUPLEX_OPTIONS, base.duplex),
      paper: pick(parsed.paper, PAPER_OPTIONS, base.paper),
      fit: pick(parsed.fit, FIT_OPTIONS, base.fit),
      marginInches: margin,
      reverseBacks: flag(parsed.reverseBacks, false),
      rotateBacks: flag(parsed.rotateBacks, false),
      bleed: pick(parsed.bleed, BLEED_OPTIONS, base.bleed),
      cropMarks: flag(parsed.cropMarks, true),
      separateCover: flag(parsed.separateCover, false),
      blankInsideCovers: flag(parsed.blankInsideCovers, false),
    });
    if (settings.layout === 'booklet' && settings.duplex === 'single-sided') settings.duplex = 'auto';
    return settings;
  } catch {
    return null;
  }
}

function duplexHint(settings: main.ComicPrintSettings): string {
  if (settings.duplex === 'manual') {
    return 'Print the test sheet first: print FRONT, put the sheet back in the tray, print BACK. If the BACK arrow points to the opposite edge from the FRONT arrow, tick "Turn the backs upside down". If the backs land in the wrong order on a longer job, tick "Reverse the backs\' order".';
  }
  if (settings.duplex === 'single-sided') return 'Prints one side of each sheet';
  return settings.layout === 'booklet'
    ? 'Choose "flip on short edge" in the print dialog'
    : 'Choose "flip on long edge" in the print dialog';
}

function asList(value: string[] | null | undefined): string[] {
  return Array.isArray(value) ? value : [];
}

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
  const [print, setPrint] = useState<main.ComicPrintSettings>(() => readRememberedPrint() ?? defaultPrintSettings('letter'));
  const [printPreview, setPrintPreview] = useState<main.ComicPrintPreview | null>(null);
  const [printError, setPrintError] = useState('');
  // The doc and settings the shown preview (or error) answers; anything else
  // means a plan is still on its way and Export waits for it.
  const [planned, setPlanned] = useState<{doc: ComicDoc; print: main.ComicPrintSettings} | null>(null);
  const printOn = formats.includes('print');
  const printPending = printOn && (!planned || planned.doc !== doc || planned.print !== print);

  // With nothing remembered, the paper starts at the machine's region.
  useEffect(() => {
    let remembered = false;
    try {
      remembered = window.localStorage.getItem(PRINT_KEY) !== null;
    } catch {
      // ignore storage failure
    }
    if (remembered) return;
    let live = true;
    Promise.resolve(DefaultDocumentPaperSize())
      .then((paper) => {
        if (live && (paper === 'letter' || paper === 'a4')) setPrint((prev) => ({...prev, paper}) as main.ComicPrintSettings);
      })
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, []);

  const updatePrint = (patch: Partial<main.ComicPrintSettings>) => {
    setPrint((prev) => {
      const next = {...prev, ...patch} as main.ComicPrintSettings;
      if (next.layout === 'booklet' && next.duplex === 'single-sided') next.duplex = 'auto';
      try {
        window.localStorage.setItem(PRINT_KEY, JSON.stringify(next));
      } catch {
        // ignore storage failure
      }
      return next;
    });
  };

  // The sheet-by-sheet preview, re-planned shortly after each change.
  useEffect(() => {
    if (!printOn) {
      setPrintPreview(null);
      setPrintError('');
      setPlanned(null);
      return;
    }
    let live = true;
    const timer = window.setTimeout(() => {
      Promise.resolve(PlanComicPrint(main.ComicDoc.createFrom(doc), main.ComicPrintSettings.createFrom(print)))
        .then((preview) => {
          if (!live) return;
          setPrintPreview(preview);
          setPrintError('');
          setPlanned({doc, print});
        })
        .catch((err) => {
          if (!live) return;
          setPrintPreview(null);
          setPrintError(String((err && err.message) || err));
          setPlanned({doc, print});
        });
    }, 250);
    return () => {
      live = false;
      window.clearTimeout(timer);
    };
  }, [printOn, doc, print]);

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
    if (formats.includes('print') && printPending) {
      problems.push('the print layout is still being checked');
    } else if (formats.includes('print') && printError) {
      problems.push(printError);
    }
    const warnings = [...base.warnings];
    if (formats.includes('print') && !printPending && printPreview) {
      warnings.push(...asList(printPreview.warnings));
    }
    return {problems, warnings};
  }, [doc, formats, outputDir, printError, printPreview, printPending]);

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
      print: printOn ? main.ComicPrintSettings.createFrom(print) : null,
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

          {printOn ? (
            <div className="comic-export-section">
              <strong>Print PDF</strong>
              <div className="comic-format-list" role="radiogroup" aria-label="Print layout">
                {LAYOUT_OPTIONS.map(([id, label]) => (
                  <label key={id} className="comic-check-inline">
                    <input
                      type="radio"
                      name="comic-print-layout"
                      checked={print.layout === id}
                      disabled={isRunning}
                      onChange={() => updatePrint({layout: id})}
                    />
                    <span>{label}</span>
                  </label>
                ))}
              </div>
              <div className="comic-modal-grid">
                {print.layout !== 'shop' ? (
                  <div className="comic-field">
                    <span className="field-label-row">
                      <label htmlFor="comic-print-duplex">Printer</label>
                      <InfoHint label="Printer help" text={duplexHint(print)} />
                    </span>
                    <select
                      id="comic-print-duplex"
                      value={print.duplex}
                      disabled={isRunning}
                      onChange={(e) => updatePrint({duplex: e.target.value})}
                    >
                      <option value="auto">Prints both sides automatically</option>
                      <option value="manual">Prints one side at a time (manual)</option>
                      <option value="single-sided" disabled={print.layout === 'booklet'}>Single-sided</option>
                    </select>
                  </div>
                ) : null}
                {print.layout !== 'shop' ? (
                  <label className="comic-field">
                    <span>Paper</span>
                    <select value={print.paper} disabled={isRunning} onChange={(e) => updatePrint({paper: e.target.value})}>
                      {PAPER_OPTIONS.map(([id, label]) => (
                        <option key={id} value={id}>{label}</option>
                      ))}
                    </select>
                  </label>
                ) : null}
                {print.layout !== 'shop' ? (
                  <label className="comic-field">
                    <span>Fit</span>
                    <select value={print.fit} disabled={isRunning} onChange={(e) => updatePrint({fit: e.target.value})}>
                      <option value="fit">Fit</option>
                      <option value="fill">Fill</option>
                      <option value="actual">Actual size</option>
                    </select>
                  </label>
                ) : null}
                {print.layout !== 'shop' ? (
                  <label className="comic-field">
                    <span>Margin (inches)</span>
                    <input
                      type="number"
                      min={0}
                      max={0.5}
                      step={0.05}
                      value={print.marginInches}
                      disabled={isRunning}
                      onChange={(e) => updatePrint({marginInches: Number(e.target.value)})}
                    />
                  </label>
                ) : null}
                {print.layout === 'shop' ? (
                  <label className="comic-field">
                    <span>Bleed</span>
                    <select value={print.bleed} disabled={isRunning} onChange={(e) => updatePrint({bleed: e.target.value})}>
                      {BLEED_OPTIONS.map(([id, label]) => (
                        <option key={id} value={id}>{label}</option>
                      ))}
                    </select>
                  </label>
                ) : null}
              </div>
              {print.layout !== 'shop' && print.duplex === 'manual' ? (
                <>
                  <label className="comic-check-inline">
                    <input type="checkbox" checked={Boolean(print.reverseBacks)} disabled={isRunning} onChange={(e) => updatePrint({reverseBacks: e.target.checked})} />
                    <span>Reverse the backs’ order</span>
                  </label>
                  <label className="comic-check-inline">
                    <input type="checkbox" checked={Boolean(print.rotateBacks)} disabled={isRunning} onChange={(e) => updatePrint({rotateBacks: e.target.checked})} />
                    <span>Turn the backs upside down</span>
                  </label>
                </>
              ) : null}
              {print.layout === 'shop' ? (
                <>
                  <label className="comic-check-inline">
                    <input type="checkbox" checked={print.cropMarks} disabled={isRunning} onChange={(e) => updatePrint({cropMarks: e.target.checked})} />
                    <span>Crop marks</span>
                  </label>
                  <label className="comic-check-inline">
                    <input type="checkbox" checked={Boolean(print.separateCover)} disabled={isRunning} onChange={(e) => updatePrint({separateCover: e.target.checked})} />
                    <span>Covers as a separate file</span>
                  </label>
                </>
              ) : null}
              {insideCoversApply(print) ? (
                <label className="comic-check-inline">
                  <input type="checkbox" checked={Boolean(print.blankInsideCovers)} disabled={isRunning} onChange={(e) => updatePrint({blankInsideCovers: e.target.checked})} />
                  <span>Leave the inside covers blank</span>
                </label>
              ) : null}
              {printPreview ? (
                <div className="comic-print-preview" aria-busy={printPending}>
                  <span>{printPending ? 'Preview (updating…)' : 'Preview'}</span>
                  <ul className="comic-print-sheets">
                    {asList(printPreview.sheets).map((line, index) => (
                      <li key={index}>{line}</li>
                    ))}
                  </ul>
                  <ul className="comic-print-files">
                    {asList(printPreview.files).map((name) => (
                      <li key={name}>{name}</li>
                    ))}
                  </ul>
                </div>
              ) : null}
            </div>
          ) : null}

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

import {useEffect, useState} from 'react';
import {ListToolPacks} from '../../wailsjs/go/main/App';
import {main} from '../../wailsjs/go/models';

// useToolPacks owns the Tool packs listing on the Tools tab: every pack file
// under the two roots with the tool it declares, or the load error that keeps
// it out of the registry. The registry re-reads the disk on every turn, so the
// listing is a report rather than a cache — it loads when the tab opens and
// again when the section's Re-scan nonce bumps (a pack file added or edited
// while Settings is open would otherwise not show until the tab was left and
// reopened).
function useToolPacks({configLoaded, toolsTabOpen}: {configLoaded: boolean; toolsTabOpen: boolean}) {
  const [toolPacksReport, setToolPacksReport] = useState<main.ToolPackReport | null>(null);
  const [toolPacksNonce, setToolPacksNonce] = useState(0);
  const [toolPacksScanning, setToolPacksScanning] = useState(false);
  // A report that could not be read is said so (an unreadable storage root,
  // a failed binding); it must not sit as an eternal "Scanning…".
  const [toolPacksFailed, setToolPacksFailed] = useState(false);

  useEffect(() => {
    if (!configLoaded || !toolsTabOpen) {
      return;
    }
    let cancelled = false;
    ListToolPacks()
      .then((report) => {
        if (!cancelled) {
          setToolPacksReport(report);
          setToolPacksFailed(false);
        }
      })
      .catch(() => {
        if (!cancelled) {
          setToolPacksReport(null);
          setToolPacksFailed(true);
        }
      })
      .finally(() => {
        if (!cancelled) {
          setToolPacksScanning(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [configLoaded, toolsTabOpen, toolPacksNonce]);

  const rescanToolPacks = () => {
    setToolPacksScanning(true);
    setToolPacksNonce((nonce) => nonce + 1);
  };

  return {toolPacksReport, toolPacksScanning, toolPacksFailed, rescanToolPacks};
}

export {useToolPacks};

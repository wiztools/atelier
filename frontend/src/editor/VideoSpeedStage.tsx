import {useEffect, useRef, useState} from 'react';
import {formatTime} from './VideoTimelineControls';
import {formatVideoSpeed, speedAt, VideoSpeedDraft} from './videoSpeedModel';

type FrameVideo = HTMLVideoElement & {
  requestVideoFrameCallback?: (callback: (now: number, metadata: {mediaTime: number}) => void) => number;
  cancelVideoFrameCallback?: (handle: number) => void;
};

// VideoSpeedStage is the speed tool's stage: the source clip full-width (the
// trim stage's shape) with no crop machinery. The preview plays at the speed
// of the range under the playhead, so what the user sees and hears matches
// the render without one — WebKit keeps pitch by default, as the render's
// atempo does. A paused playhead can rest anywhere, and the rate follows it
// so pressing play starts at the right speed. The readout names the range's
// speed, and says when the player is not keeping up with it.
export function VideoSpeedStage(props: {
  sourceUrl: string;
  currentTime: number;
  playing: boolean;
  muted: boolean;
  draft: VideoSpeedDraft;
  duration: number;
  onTimeChange: (timeSeconds: number) => void;
  onPlayingChange: (playing: boolean) => void;
  onMutedChange: (muted: boolean) => void;
}) {
  const videoRef = useRef<FrameVideo | null>(null);
  const frameRef = useRef<number | null>(null);
  const rafRef = useRef<number | null>(null);
  const [previewError, setPreviewError] = useState('');
  const [rate, setRate] = useState(1);
  const [lagging, setLagging] = useState(false);

  // Live props for the frame callback, which would otherwise close over a
  // stale draft.
  const draftRef = useRef(props.draft);
  draftRef.current = props.draft;
  const playingRef = useRef(props.playing);
  playingRef.current = props.playing;
  const timeChangeRef = useRef(props.onTimeChange);
  timeChangeRef.current = props.onTimeChange;

  // applyRate holds the player at the playhead's speed. A rate the platform
  // refuses is left alone: the render is exact regardless, and the readout
  // still names the real speed.
  const applyRate = (time: number) => {
    const video = videoRef.current;
    if (!video) return;
    const next = speedAt(draftRef.current, time);
    setRate(next);
    if (video.playbackRate !== next) {
      try {
        video.playbackRate = next;
      } catch {
        // The platform has no such playback rate; the player keeps its own.
      }
    }
  };

  // trackLag measures the rate the player actually delivers. WebKit accepts
  // every rate in the supported range but stops honouring the top of it: a
  // WKWebView probe (macOS 27.2) played 0.25x through 4x exactly and 8x at
  // about 1.7x, reporting 8 the while. Each half-second of playback compares
  // the media time advanced with wall time; two short windows in a row flag
  // the preview as lagging and one full window clears it, so a buffering
  // stall alone does not. The render is exact regardless.
  const lagWindow = useRef<{wall: number; media: number; short: number} | null>(null);
  const trackLag = (wall: number, mediaTime: number, seeking: boolean) => {
    if (!playingRef.current || seeking) {
      lagWindow.current = null;
      return;
    }
    const sample = lagWindow.current;
    if (!sample) {
      lagWindow.current = {wall, media: mediaTime, short: 0};
      return;
    }
    const wallSpan = wall - sample.wall;
    if (wallSpan < 500) return;
    const want = speedAt(draftRef.current, mediaTime);
    const delivered = ((mediaTime - sample.media) * 1000) / wallSpan;
    const short = delivered < want * 0.75 ? sample.short + 1 : 0;
    lagWindow.current = {wall, media: mediaTime, short};
    setLagging(short >= 2);
  };

  // The verdict belongs to playback: a paused player is not lagging.
  useEffect(() => {
    if (!props.playing) setLagging(false);
  }, [props.playing]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video || props.playing || video.seeking || Math.abs(video.currentTime - props.currentTime) <= 0.001) return;
    video.currentTime = props.currentTime;
  }, [props.currentTime, props.sourceUrl, props.playing]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    if (props.playing) {
      video.play().catch(() => {
        if (video.muted) {
          props.onPlayingChange(false);
          return;
        }
        // Playback policy can refuse unmuted playback outside a user gesture —
        // fall back to a silent retry instead of a dead play button.
        video.muted = true;
        props.onMutedChange(true);
        void video.play().catch(() => props.onPlayingChange(false));
      });
    } else {
      video.pause();
    }
  }, [props.playing, props.sourceUrl]);

  // A range edited or moved under a resting playhead retimes it at once.
  useEffect(() => {
    applyRate(props.currentTime);
  }, [props.draft, props.currentTime, props.sourceUrl]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    let stopped = false;
    const tick = (now?: number, metadata?: {mediaTime: number}) => {
      if (stopped) return;
      const time = metadata?.mediaTime ?? video.currentTime ?? 0;
      if (!video.seeking) {
        if (playingRef.current) {
          timeChangeRef.current(time);
        }
        // Crossing a range edge changes the speed mid-playback.
        applyRate(time);
      }
      trackLag(now ?? performance.now(), time, video.seeking);
      if (video.requestVideoFrameCallback) {
        frameRef.current = video.requestVideoFrameCallback(tick);
      } else {
        rafRef.current = window.requestAnimationFrame(() => tick());
      }
    };
    if (video.requestVideoFrameCallback) {
      frameRef.current = video.requestVideoFrameCallback(tick);
    } else {
      rafRef.current = window.requestAnimationFrame(() => tick());
    }
    return () => {
      stopped = true;
      if (frameRef.current !== null && video.cancelVideoFrameCallback) video.cancelVideoFrameCallback(frameRef.current);
      if (rafRef.current !== null) window.cancelAnimationFrame(rafRef.current);
      frameRef.current = null;
      rafRef.current = null;
    };
  }, [props.sourceUrl]);

  return (
    <div className="video-stage solo">
      <div className="video-stage-panel">
        <div className="video-stage-panel-title">
          <span>Source</span>
          <span>
            {rate !== 1 ? `${formatVideoSpeed(rate)} · ` : ''}
            {lagging ? 'preview lagging, the render is exact · ' : ''}
            {formatTime(props.currentTime)} / {formatTime(props.duration)}
          </span>
        </div>
        <div className="video-stage-media-frame">
          <video
            ref={videoRef}
            className="video-stage-source"
            src={props.sourceUrl}
            playsInline
            muted={props.muted}
            preload="auto"
            onLoadedMetadata={() => {
              if (!videoRef.current) return;
              videoRef.current.currentTime = props.currentTime;
              applyRate(props.currentTime);
            }}
            onEnded={() => props.onPlayingChange(false)}
            onError={() => setPreviewError('The video could not be played.')}
            onPlay={() => props.onPlayingChange(true)}
            onPause={() => props.onPlayingChange(false)}
          />
          {previewError ? <span className="video-stage-preview-error">Preview unavailable</span> : null}
        </div>
      </div>
    </div>
  );
}

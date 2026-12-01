import React, { useEffect, useId, useRef, useState } from 'react';
import Hls from 'hls.js';
import {
  X,
  Play,
  Pause,
  Volume2,
  VolumeX,
  Maximize,
  RotateCcw,
  AlertCircle,
  Loader2,
  Tv,
  ChevronLeft,
  ChevronRight,
  Terminal,
} from 'lucide-react';
import { api, Stream } from '../api';

const ChannelLogo: React.FC<{ url?: string; name: string }> = ({ url, name }) => {
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    setFailed(false);
  }, [url]);

  if (!url || failed) {
    return <Tv className="w-5 h-5 text-slate-600" />;
  }

  return (
    <img
      src={url}
      alt={name}
      className="w-8 h-8 object-contain"
      onError={() => setFailed(true)}
      loading="lazy"
    />
  );
};

interface StreamPlayerModalProps {
  stream: Stream;
  onClose: () => void;
  onPrevChannel?: () => void;
  onNextChannel?: () => void;
  onViewLogs?: (stream: Stream) => void;
}

const isMobileDevice = (): boolean => {
  if (typeof window === 'undefined' || typeof navigator === 'undefined') return false;
  const ua = navigator.userAgent || '';
  const isIOS = /iPad|iPhone|iPod/.test(ua);
  const isIPadOS =
    (navigator.platform === 'MacIntel' || /Macintosh/.test(ua)) &&
    (navigator.maxTouchPoints > 1 || (navigator as any).standalone !== undefined);
  const isAndroid = /Android/i.test(ua);
  const isMobile = /Mobile|Silk|CriOS|FxiOS|EdgiOS/i.test(ua);
  return isIOS || isIPadOS || isAndroid || isMobile;
};

const formatCodecDiagnostic = (meta: Stream, engine?: 'Auto' | 'HLS.js' | 'Native'): string | null => {
  const v = (meta.video_codec || '').toLowerCase();
  const a = (meta.audio_codec || '').toLowerCase();
  const decoderLabel = engine === 'Native' ? 'native browser player' : 'browser MSE decoder';
  if (v === 'mpeg2video') {
    return 'Stream uses MPEG-2 video, which browsers cannot decode natively. Use an external IPTV player (VLC, Jellyfin, TiviMate) to play this channel.';
  }
  if (v === 'hevc' || v === 'h265') {
    return engine === 'Native'
      ? 'Stream uses HEVC (H.265) video, which this browser could not decode natively. Use an external IPTV player (VLC, Jellyfin, TiviMate).'
      : 'Stream uses HEVC (H.265) video, which may not be supported by this browser MSE decoder. Try switching to Native engine or an external IPTV player.';
  }
  if (a === 'ac3' || a === 'eac3') {
    return `Stream uses ${a.toUpperCase()} broadcast audio, which this ${decoderLabel} may not support.`;
  }
  return null;
};

export const StreamPlayerModal: React.FC<StreamPlayerModalProps> = ({
  stream,
  onClose,
  onPrevChannel,
  onNextChannel,
  onViewLogs,
}) => {
  const titleId = useId();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const hlsRef = useRef<Hls | null>(null);
  const cleanupNativeRef = useRef<(() => void) | null>(null);
  const fallbackAttemptedRef = useRef<{ hlsToNative: boolean; nativeToHls: boolean }>({
    hlsToNative: false,
    nativeToHls: false,
  });

  // Watchdog refs
  const startedAtRef = useRef<number>(Date.now());
  const firstFragLoadedAtRef = useRef<number | null>(null);
  const swapCodecTriedRef = useRef<boolean>(false);
  const mediaProblemCountRef = useRef<number>(0);
  const playbackConfirmedRef = useRef<boolean>(false);
  const engineRef = useRef<'Auto' | 'HLS.js' | 'Native'>('Auto');

  const [isPlaying, setIsPlaying] = useState<boolean>(true);
  const [isMuted, setIsMuted] = useState<boolean>(false);
  const [volume, setVolume] = useState<number>(1);
  const [resolution, setResolution] = useState<string>('Detecting...');
  const [bufferLen, setBufferLen] = useState<number>(0);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [isStarting, setIsStarting] = useState<boolean>(true);
  const [playerEngine, setPlayerEngine] = useState<'Auto' | 'HLS.js' | 'Native'>('Auto');
  const [canSwitchEngine, setCanSwitchEngine] = useState<boolean>(false);
  const [liveMeta, setLiveMeta] = useState<Stream>(stream);
  const liveMetaRef = useRef<Stream>(stream);

  const displayPlaybackUrl =
    stream.playback_url ||
    `${window.location.origin}/stream/${stream.slug}/${stream.slug}.m3u8`;
  const previewPlaybackUrl = `${displayPlaybackUrl}${displayPlaybackUrl.includes('?') ? '&' : '?'}preview=1`;

  // Manage native modal dialog lifecycle, Escape/back-gesture, and light-dismiss fallback
  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;

    if (!dialog.open) {
      dialog.showModal();
    }

    // Mandatory fallback for browsers without <dialog closedby="any"> (e.g. Safari)
    if (!('closedBy' in HTMLDialogElement.prototype)) {
      const isOutside = (e: PointerEvent) => {
        const r = dialog.getBoundingClientRect();
        return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
      };
      let pressedOutside = false;
      const onPointerDown = (e: PointerEvent) => {
        pressedOutside = isOutside(e);
      };
      const onPointerUp = (e: PointerEvent) => {
        if (pressedOutside && isOutside(e)) {
          dialog.close();
        }
        pressedOutside = false;
      };
      const onPointerCancel = () => {
        pressedOutside = false;
      };
      dialog.addEventListener('pointerdown', onPointerDown);
      dialog.addEventListener('pointerup', onPointerUp);
      dialog.addEventListener('pointercancel', onPointerCancel);
      return () => {
        dialog.removeEventListener('pointerdown', onPointerDown);
        dialog.removeEventListener('pointerup', onPointerUp);
        dialog.removeEventListener('pointercancel', onPointerCancel);
      };
    }
  }, []);

  const handleDialogClose = () => {
    if (dialogRef.current) {
      dialogRef.current.returnValue = '';
    }
    onClose();
  };

  const handleRequestClose = () => {
    if (dialogRef.current?.open) {
      dialogRef.current.close();
    } else {
      onClose();
    }
  };

  const teardownPlayers = () => {
    if (cleanupNativeRef.current) {
      cleanupNativeRef.current();
      cleanupNativeRef.current = null;
    }
    if (hlsRef.current) {
      hlsRef.current.destroy();
      hlsRef.current = null;
    }
  };

  const setupNativePlayer = (video: HTMLVideoElement, url: string): (() => void) => {
    setPlayerEngine('Native');
    engineRef.current = 'Native';
    startedAtRef.current = Date.now();
    firstFragLoadedAtRef.current = null;

    video.src = url;
    video.load();

    const onLoadedMetadata = () => {
      if (video.videoWidth && video.videoHeight) {
        setResolution(`${video.videoWidth}x${video.videoHeight}`);
      }
      video.play().catch(() => {
        // Mobile / iOS autoplay policy requires mute first
        video.muted = true;
        setIsMuted(true);
        video.play().catch((err) => {
          console.warn('Muted autoplay also failed:', err);
        });
      });
    };

    const onPlaying = () => {
      playbackConfirmedRef.current = true;
      setIsStarting(false);
      setIsPlaying(true);
      setErrorMsg(null);
      if (video.videoWidth && video.videoHeight) {
        setResolution(`${video.videoWidth}x${video.videoHeight}`);
      }
    };

    const onError = () => {
      const err = video.error;
      if (err && err.code !== MediaError.MEDIA_ERR_ABORTED) {
        console.warn('Native video error:', err.code, err.message);

        if (Hls.isSupported() && !fallbackAttemptedRef.current.nativeToHls) {
          console.info('Native player error. Falling back to HLS.js engine...');
          fallbackAttemptedRef.current.nativeToHls = true;
          setErrorMsg(null);

          video.removeEventListener('loadedmetadata', onLoadedMetadata);
          video.removeEventListener('playing', onPlaying);
          video.removeEventListener('error', onError);
          video.removeAttribute('src');
          video.load();
          cleanupNativeRef.current = null;

          setupHlsPlayer(video, url);
          return;
        }

        const codecHint = formatCodecDiagnostic(liveMetaRef.current, 'Native');
        let msg = codecHint || 'Failed to load live video stream.';
        if (!codecHint) {
          if (err.code === MediaError.MEDIA_ERR_NETWORK) {
            msg = 'Network or upstream stream error while loading live video.';
          } else if (err.code === MediaError.MEDIA_ERR_DECODE) {
            msg = 'Video decoding error on live stream (unsupported broadcast audio/video track or encrypted feed).';
          } else if (err.code === MediaError.MEDIA_ERR_SRC_NOT_SUPPORTED) {
            msg = 'Stream source unavailable or format not supported by browser native player.';
          }
        }
        setErrorMsg(msg);
        setIsStarting(false);
      }
    };

    video.addEventListener('loadedmetadata', onLoadedMetadata);
    video.addEventListener('playing', onPlaying);
    video.addEventListener('error', onError);

    return () => {
      video.removeEventListener('loadedmetadata', onLoadedMetadata);
      video.removeEventListener('playing', onPlaying);
      video.removeEventListener('error', onError);
      video.removeAttribute('src');
      video.load();
    };
  };

  const setupHlsPlayer = (video: HTMLVideoElement, url: string) => {
    setPlayerEngine('HLS.js');
    engineRef.current = 'HLS.js';
    startedAtRef.current = Date.now();
    firstFragLoadedAtRef.current = null;
    swapCodecTriedRef.current = false;
    mediaProblemCountRef.current = 0;

    let mediaRecoveryAttempts = 0;
    let lastMediaRecoveryTime = 0;

    const isMobile = isMobileDevice();

    const hls = new Hls({
      // WebKit on iOS/iPadOS has worker ArrayBuffer transfer bugs; disable workers on mobile
      enableWorker: !isMobile,
      lowLatencyMode: false,
      // Allow Open-GOP broadcast H.264 feeds whose initial I-slices are non-IDR
      forceKeyFrameOnDiscontinuity: false,
      backBufferLength: 15,
      maxBufferLength: 30,
      maxMaxBufferLength: 60,
      liveSyncDurationCount: isMobile ? 4 : 3,
      liveMaxLatencyDurationCount: 10,
      liveDurationInfinity: true,
      highBufferWatchdogPeriod: 2,
      maxBufferHole: 0.5,
      nudgeMaxRetry: 10,
      nudgeOffset: 0.2,
      manifestLoadingTimeOut: 15000,
      manifestLoadingMaxRetry: 6,
      manifestLoadingRetryDelay: 800,
      levelLoadingMaxRetry: 10,
      levelLoadingRetryDelay: 800,
      fragLoadingMaxRetry: 6,
      fragLoadingRetryDelay: 800,
    });

    hlsRef.current = hls;
    hls.loadSource(url);
    hls.attachMedia(video);

    hls.on(Hls.Events.MANIFEST_PARSED, () => {
      video.play().catch(() => {
        video.muted = true;
        setIsMuted(true);
        video.play().catch(() => {});
      });
    });

    hls.on(Hls.Events.FRAG_LOADED, (_event, data) => {
      const fragUrl = data?.frag?.url || '';
      if (!fragUrl.endsWith('/loading.ts') && !firstFragLoadedAtRef.current) {
        firstFragLoadedAtRef.current = Date.now();
      }
    });

    hls.on(Hls.Events.LEVEL_LOADED, (_event, data) => {
      if (data.details && data.details.totalduration && video.buffered.length > 0) {
        const end = video.buffered.end(video.buffered.length - 1);
        const buf = Math.max(0, Number((end - video.currentTime).toFixed(1)));
        setBufferLen(buf);
        if (buf > 0 && video.videoWidth > 0) {
          playbackConfirmedRef.current = true;
          setIsStarting(false);
        }
      }
    });

    hls.on(Hls.Events.FRAG_BUFFERED, () => {
      setErrorMsg(null);
      mediaRecoveryAttempts = 0;
      mediaProblemCountRef.current = 0;
      const meta = liveMetaRef.current;
      const hasVideoDimensions = Boolean(video.videoWidth && video.videoHeight);
      const isAudioOnlyStream = !meta.video_codec;
      if (hasVideoDimensions || (isAudioOnlyStream && video.buffered.length > 0)) {
        playbackConfirmedRef.current = true;
        setIsStarting(false);
      }
      if (hasVideoDimensions) {
        setResolution(`${video.videoWidth}x${video.videoHeight}`);
      }
    });

    hls.on(Hls.Events.FRAG_CHANGED, () => {
      if (video.videoWidth && video.videoHeight) {
        setResolution(`${video.videoWidth}x${video.videoHeight}`);
      }
    });

    hls.on(Hls.Events.ERROR, (_event, data) => {
      // Fail fast on HTTP 502 from backend (?preview=1) even if HLS.js marked the first attempt non-fatal
      if (data.type === Hls.ErrorTypes.NETWORK_ERROR && data.response?.code === 502) {
        let detail = liveMetaRef.current.error_message;
        try {
          const respData = (data.response as { data?: unknown } | undefined)?.data;
          if (typeof respData === 'string' && respData) {
            const parsed = JSON.parse(respData);
            if (parsed?.error) detail = parsed.error;
          } else {
            const xhr = data.networkDetails as XMLHttpRequest | undefined;
            if (xhr?.responseText) {
              const parsed = JSON.parse(xhr.responseText);
              if (parsed?.error) detail = parsed.error;
            }
          }
        } catch {
          // Ignore non-JSON error bodies
        }
        setIsStarting(false);
        setErrorMsg(detail || 'FFmpeg failed to open upstream source. Check logs for details.');
        hls.destroy();
        hlsRef.current = null;
        return;
      }

      if (!data.fatal) {
        if (
          data.details === Hls.ErrorDetails.FRAG_PARSING_ERROR ||
          data.details === Hls.ErrorDetails.BUFFER_ADD_CODEC_ERROR ||
          data.details === Hls.ErrorDetails.BUFFER_APPEND_ERROR ||
          data.details === Hls.ErrorDetails.BUFFER_INCOMPATIBLE_CODECS_ERROR
        ) {
          mediaProblemCountRef.current++;
          console.warn('HLS.js non-fatal media error:', data.details, data.reason || '');
        }
        return;
      }

      switch (data.type) {
        case Hls.ErrorTypes.NETWORK_ERROR: {
          const status = data.response?.code;
          setIsStarting(false);
          setErrorMsg(
            status === 503
              ? 'Timed out waiting for FFmpeg pipeline to produce live segments. Click Retry or View Logs.'
              : 'Network error encountered while loading live stream. Click Retry to reconnect.'
          );
          hls.destroy();
          hlsRef.current = null;
          break;
        }
        case Hls.ErrorTypes.MEDIA_ERROR: {
          const now = Date.now();
          if (now - lastMediaRecoveryTime > 15000) {
            mediaRecoveryAttempts = 0;
          }
          lastMediaRecoveryTime = now;
          mediaRecoveryAttempts++;

          if (mediaRecoveryAttempts === 1) {
            hls.recoverMediaError();
          } else if (mediaRecoveryAttempts === 2) {
            hls.swapAudioCodec();
            hls.recoverMediaError();
          } else {
            const canPlayNative = Boolean(video.canPlayType('application/vnd.apple.mpegurl'));
            if (canPlayNative && !fallbackAttemptedRef.current.hlsToNative) {
              console.info('HLS.js fatal media error. Falling back to native player...');
              fallbackAttemptedRef.current.hlsToNative = true;
              setErrorMsg(null);
              hls.destroy();
              hlsRef.current = null;
              cleanupNativeRef.current = setupNativePlayer(video, url);
            } else {
              const codecHint = formatCodecDiagnostic(liveMetaRef.current, 'HLS.js');
              setErrorMsg(codecHint || 'Fatal media error: browser unable to decode stream segments.');
              setIsStarting(false);
              hls.destroy();
              hlsRef.current = null;
            }
          }
          break;
        }
        default:
          setErrorMsg(`Streaming error: ${data.details || 'unknown'}`);
          setIsStarting(false);
          hls.destroy();
          hlsRef.current = null;
          break;
      }
    });
  };

  const initPlayer = (forcedEngine?: 'hls' | 'native') => {
    setErrorMsg(null);
    setIsPlaying(true);
    setIsStarting(true);
    setResolution('Detecting...');
    setBufferLen(0);
    playbackConfirmedRef.current = false;
    startedAtRef.current = Date.now();
    firstFragLoadedAtRef.current = null;
    swapCodecTriedRef.current = false;
    mediaProblemCountRef.current = 0;

    teardownPlayers();

    const video = videoRef.current;
    if (!video) return;

    const canPlayNative = Boolean(video.canPlayType('application/vnd.apple.mpegurl'));
    const hlsSupported = Hls.isSupported();
    setCanSwitchEngine(canPlayNative && hlsSupported);

    if (forcedEngine === 'native' && canPlayNative) {
      cleanupNativeRef.current = setupNativePlayer(video, previewPlaybackUrl);
    } else if (forcedEngine === 'hls' && hlsSupported) {
      setupHlsPlayer(video, previewPlaybackUrl);
    } else if (hlsSupported) {
      setupHlsPlayer(video, previewPlaybackUrl);
    } else if (canPlayNative) {
      cleanupNativeRef.current = setupNativePlayer(video, previewPlaybackUrl);
    } else {
      setIsStarting(false);
      setErrorMsg('Your browser does not support HLS video playback.');
    }
  };

  const toggleEngine = () => {
    fallbackAttemptedRef.current = { hlsToNative: false, nativeToHls: false };
    if (playerEngine === 'HLS.js') {
      initPlayer('native');
    } else {
      initPlayer('hls');
    }
  };

  // Poll backend stream status & codecs so FFmpeg crashes/incompatible codecs surface immediately
  useEffect(() => {
    let active = true;
    liveMetaRef.current = stream;
    setLiveMeta(stream);

    const pollStatus = async () => {
      try {
        const latest = await api.getStream(stream.id);
        if (!active || !latest) return;
        liveMetaRef.current = latest;
        setLiveMeta(latest);

        if (latest.status === 'error' && !playbackConfirmedRef.current) {
          teardownPlayers();
          setIsStarting(false);
          setErrorMsg(latest.error_message || 'Stream failed to start in FFmpeg.');
          return;
        }
      } catch {
        // Ignore transient polling failures
      }
    };

    pollStatus();
    const timer = setInterval(pollStatus, 1500);
    return () => {
      active = false;
      clearInterval(timer);
    };
  }, [stream.id]);

  // Main player init + stall/codec recovery watchdog
  useEffect(() => {
    fallbackAttemptedRef.current = { hlsToNative: false, nativeToHls: false };
    initPlayer();

    const interval = setInterval(() => {
      const video = videoRef.current;
      if (!video) return;

      const hasBuffered = video.buffered.length > 0;
      if (hasBuffered) {
        const end = video.buffered.end(video.buffered.length - 1);
        const buf = Math.max(0, Number((end - video.currentTime).toFixed(1)));
        setBufferLen(buf);
        if (video.videoWidth && video.videoHeight) {
          setResolution(`${video.videoWidth}x${video.videoHeight}`);
        }
        const isPlayable = Boolean(video.videoWidth && video.videoHeight) || !liveMetaRef.current.video_codec;
        if (buf > 0 && video.readyState >= 2 && isPlayable) {
          playbackConfirmedRef.current = true;
          setIsStarting(false);
          return;
        }
      }

      // Watchdog when segments arrived or time elapsed without playable frames
      const now = Date.now();
      const firstFragAt = firstFragLoadedAtRef.current;
      const elapsedSinceStart = now - startedAtRef.current;

      if (engineRef.current === 'HLS.js' && hlsRef.current && !playbackConfirmedRef.current) {
        const stalledAfterFrags = firstFragAt !== null && now - firstFragAt >= 4000;
        const repeatedMediaProblems = mediaProblemCountRef.current >= 2 && elapsedSinceStart >= 2500;

        if (stalledAfterFrags || repeatedMediaProblems) {
          if (!swapCodecTriedRef.current && mediaProblemCountRef.current > 0) {
            swapCodecTriedRef.current = true;
            console.info('HLS.js stalled with media decode errors; attempting audio codec swap & media recovery...');
            hlsRef.current.swapAudioCodec();
            hlsRef.current.recoverMediaError();
            return;
          }

          const canPlayNative = Boolean(video.canPlayType('application/vnd.apple.mpegurl'));
          if (canPlayNative && !fallbackAttemptedRef.current.hlsToNative && now - (firstFragAt || startedAtRef.current) >= 6500) {
            console.info('HLS.js remained stalled with 0s buffer; switching automatically to Native player...');
            fallbackAttemptedRef.current.hlsToNative = true;
            teardownPlayers();
            cleanupNativeRef.current = setupNativePlayer(video, previewPlaybackUrl);
            return;
          }

          if (now - (firstFragAt || startedAtRef.current) >= 9500) {
            const codecHint = formatCodecDiagnostic(liveMetaRef.current, 'HLS.js');
            teardownPlayers();
            setIsStarting(false);
            setErrorMsg(
              codecHint ||
                'Segments are arriving from FFmpeg, but the browser could not decode video/audio (possible scrambled/encrypted channel or unsupported broadcast codec).'
            );
          }
        }
      } else if (engineRef.current === 'Native' && !playbackConfirmedRef.current && elapsedSinceStart >= 10000) {
        const codecHint = formatCodecDiagnostic(liveMetaRef.current, 'Native');
        teardownPlayers();
        setIsStarting(false);
        setErrorMsg(
          codecHint ||
            'Stream timed out waiting for browser native playback (possible scrambled/encrypted feed or unsupported codec).'
        );
      }
    }, 1000);

    return () => {
      clearInterval(interval);
      teardownPlayers();
    };
  }, [stream.id, previewPlaybackUrl]);

  const handleRetry = async () => {
    const status = liveMetaRef.current.status;
    if (status === 'error' || status === 'stopped') {
      try {
        await api.startStream(stream.id);
      } catch {
        // Proceed with preview player reload even if explicit start returns an error
      }
    }
    initPlayer();
  };

  const togglePlay = () => {
    const video = videoRef.current;
    if (!video) return;
    if (video.paused) {
      video.play().catch(() => {});
      setIsPlaying(true);
    } else {
      video.pause();
      setIsPlaying(false);
    }
  };

  const toggleMute = () => {
    const video = videoRef.current;
    if (!video) return;
    video.muted = !video.muted;
    setIsMuted(video.muted);
  };

  const handleVolumeChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const val = parseFloat(e.target.value);
    setVolume(val);
    const video = videoRef.current;
    if (video) {
      video.volume = val;
      video.muted = val === 0;
      setIsMuted(val === 0);
    }
  };

  const toggleFullscreen = () => {
    const video = videoRef.current;
    if (!video) return;
    if (!document.fullscreenElement) {
      if (video.requestFullscreen) {
        video.requestFullscreen().catch(() => {});
      } else if ((video as any).webkitEnterFullscreen) {
        (video as any).webkitEnterFullscreen();
      }
    } else {
      if (document.exitFullscreen) {
        document.exitFullscreen().catch(() => {});
      }
    }
  };

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      {...({ closedby: 'any' } as any)}
      onClose={handleDialogClose}
      className="w-[min(56rem,calc(100vw-1rem))] max-w-4xl max-h-[92dvh] m-auto p-0 bg-transparent border-0 text-slate-100 overflow-visible"
    >
      <div className="bg-slate-900 border border-slate-800 rounded-2xl w-full max-w-full min-w-0 overflow-hidden shadow-2xl flex flex-col max-h-[92dvh]">
        {/* Header */}
        <div className="flex items-center justify-between gap-2 px-3 sm:px-6 py-3 sm:py-4 border-b border-slate-800 bg-slate-900/80 min-w-0">
          <div className="flex items-center space-x-2.5 sm:space-x-3 min-w-0 flex-1">
            <div className="w-9 h-9 rounded-xl bg-slate-950 border border-slate-800 flex items-center justify-center overflow-hidden shrink-0">
              <ChannelLogo url={stream.logo_url} name={stream.name} />
            </div>
            <div className="min-w-0 flex-1">
              <div className="flex items-center space-x-2 min-w-0">
                <h1 id={titleId} className="text-sm sm:text-base font-bold text-white leading-tight truncate">
                  {stream.name}
                </h1>
                {stream.tvg_chno && (
                  <span className="shrink-0 text-[11px] font-mono font-bold px-1.5 py-0.5 rounded bg-indigo-500/10 text-indigo-400 border border-indigo-500/20">
                    #{stream.tvg_chno}
                  </span>
                )}
                <span className="shrink-0 text-[10px] font-mono px-2 py-0.5 rounded-full bg-emerald-500/10 text-emerald-400 border border-emerald-500/20 flex items-center space-x-1">
                  <span className="w-1.5 h-1.5 rounded-full bg-emerald-400 animate-pulse" />
                  <span>LIVE</span>
                </span>
              </div>
              <p className="text-[11px] sm:text-xs font-mono text-slate-400 mt-0.5 truncate">
                {displayPlaybackUrl}
              </p>
            </div>
          </div>

          <div className="flex items-center space-x-1 shrink-0">
            {onPrevChannel && (
              <button
                type="button"
                onClick={onPrevChannel}
                title="Previous channel"
                aria-label="Previous channel"
                className="text-slate-400 hover:text-white p-1.5 sm:p-2 rounded-lg hover:bg-slate-800 transition-colors"
              >
                <ChevronLeft className="w-4 h-4 sm:w-5 sm:h-5" />
              </button>
            )}
            {onNextChannel && (
              <button
                type="button"
                onClick={onNextChannel}
                title="Next channel"
                aria-label="Next channel"
                className="text-slate-400 hover:text-white p-1.5 sm:p-2 rounded-lg hover:bg-slate-800 transition-colors"
              >
                <ChevronRight className="w-4 h-4 sm:w-5 sm:h-5" />
              </button>
            )}
            <button
              type="button"
              autoFocus
              onClick={handleRequestClose}
              title="Close preview (Esc)"
              aria-label="Close preview"
              className="text-slate-400 hover:text-white p-1.5 sm:p-2 rounded-lg hover:bg-slate-800 transition-colors"
            >
              <X className="w-5 h-5" />
            </button>
          </div>
        </div>

        {/* Video Canvas */}
        <div className="relative bg-black aspect-video flex items-center justify-center min-h-0">
          <video
            ref={videoRef}
            className="w-full h-full object-contain"
            style={{
              transform: 'translateZ(0)',
              WebkitTransform: 'translateZ(0)',
              backfaceVisibility: 'hidden',
              WebkitBackfaceVisibility: 'hidden',
              willChange: 'transform',
            }}
            playsInline
            webkit-playsinline="true"
            x5-playsinline="true"
            x5-video-player-type="h5-page"
            preload="auto"
            autoPlay
            onPlay={() => {
              setIsPlaying(true);
            }}
            onPlaying={() => {
              playbackConfirmedRef.current = true;
              setIsPlaying(true);
              setIsStarting(false);
              setErrorMsg(null);
              const v = videoRef.current;
              if (v && v.videoWidth && v.videoHeight) {
                setResolution(`${v.videoWidth}x${v.videoHeight}`);
              }
            }}
            onPause={() => setIsPlaying(false)}
          />

          {isStarting && (
            <div className="absolute inset-0 bg-black/65 flex flex-col items-center justify-center space-y-3 p-4">
              <Loader2 className="w-10 h-10 text-indigo-400 animate-spin" />
              <div className="text-center">
                <p className="text-sm font-semibold text-white">Starting Live Stream...</p>
                <p className="text-xs text-slate-400 mt-1">
                  Connecting to FFmpeg pipeline and buffering live segments
                </p>
              </div>
            </div>
          )}

          {errorMsg && (
            <div className="absolute top-3 left-3 right-3 bg-red-950/95 border border-red-800/80 rounded-xl p-3 flex flex-wrap items-center justify-between gap-2 text-red-200 shadow-lg">
              <div className="flex items-start space-x-2.5 min-w-0 flex-1">
                <AlertCircle className="w-5 h-5 text-red-400 shrink-0 mt-0.5" />
                <div className="text-xs leading-relaxed break-words">
                  <span className="font-semibold">{errorMsg}</span>
                </div>
              </div>
              <div className="flex items-center space-x-2 shrink-0">
                <button
                  type="button"
                  onClick={handleRetry}
                  className="px-2.5 py-1 rounded-lg bg-red-900/70 hover:bg-red-800 text-red-100 text-[11px] font-semibold border border-red-700/70 transition-colors"
                >
                  Retry
                </button>
                {onViewLogs && (
                  <button
                    type="button"
                    onClick={() => onViewLogs(liveMeta)}
                    className="flex items-center space-x-1 px-2.5 py-1 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-200 text-[11px] font-semibold border border-slate-700 transition-colors"
                  >
                    <Terminal className="w-3 h-3" />
                    <span>View Logs</span>
                  </button>
                )}
              </div>
            </div>
          )}
        </div>

        {/* Bottom Bar & Stats */}
        <div className="px-3 sm:px-6 py-3 bg-slate-950/90 border-t border-slate-800 flex flex-wrap items-center justify-between gap-3">
          {/* Controls */}
          <div className="flex items-center space-x-2.5 sm:space-x-3">
            <button
              type="button"
              onClick={togglePlay}
              className="p-2 rounded-lg bg-indigo-600 hover:bg-indigo-500 text-white transition-colors"
              title={isPlaying ? 'Pause' : 'Play'}
              aria-label={isPlaying ? 'Pause' : 'Play'}
            >
              {isPlaying ? <Pause className="w-4 h-4" /> : <Play className="w-4 h-4" />}
            </button>

            <button
              type="button"
              onClick={() => initPlayer()}
              className="p-2 rounded-lg bg-slate-800 hover:bg-slate-700 text-slate-300 transition-colors"
              title="Reload Stream"
              aria-label="Reload Stream"
            >
              <RotateCcw className="w-4 h-4" />
            </button>

            <div className="flex items-center space-x-2 pl-2 border-l border-slate-800">
              <button
                type="button"
                onClick={toggleMute}
                aria-label={isMuted ? 'Unmute' : 'Mute'}
                className="p-1.5 rounded-md text-slate-400 hover:text-white transition-colors"
              >
                {isMuted || volume === 0 ? (
                  <VolumeX className="w-4 h-4 text-red-400" />
                ) : (
                  <Volume2 className="w-4 h-4" />
                )}
              </button>
              <input
                type="range"
                min="0"
                max="1"
                step="0.05"
                aria-label="Volume"
                value={isMuted ? 0 : volume}
                onChange={handleVolumeChange}
                className="w-16 sm:w-20 h-1 bg-slate-800 rounded-lg appearance-none cursor-pointer accent-indigo-500"
              />
            </div>
          </div>

          {/* Real-time Diagnostics */}
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 text-xs font-mono text-slate-400">
            <div className="flex items-center space-x-1.5">
              <span className="text-slate-500 text-[10px] uppercase">Engine:</span>{' '}
              <span className="text-slate-300 font-semibold">{playerEngine}</span>
              {canSwitchEngine && (
                <button
                  type="button"
                  onClick={toggleEngine}
                  className="ml-1 text-[10px] px-1.5 py-0.5 rounded bg-slate-800 hover:bg-slate-700 text-indigo-300 hover:text-indigo-200 border border-slate-700 transition-colors"
                  title="Switch playback engine between HLS.js and Native"
                >
                  Switch to {playerEngine === 'HLS.js' ? 'Native' : 'HLS.js'}
                </button>
              )}
            </div>
            {(liveMeta.video_codec || liveMeta.audio_codec) && (
              <div>
                <span className="text-slate-500 text-[10px] uppercase">Codec:</span>{' '}
                <span className="text-slate-300">
                  {[liveMeta.video_codec, liveMeta.audio_codec].filter(Boolean).join('/')}
                </span>
              </div>
            )}
            <div>
              <span className="text-slate-500 text-[10px] uppercase">Resolution:</span>{' '}
              <span className="text-slate-300">{resolution}</span>
            </div>
            <div>
              <span className="text-slate-500 text-[10px] uppercase">Buffer:</span>{' '}
              <span className="text-slate-300">{bufferLen}s</span>
            </div>

            <button
              type="button"
              onClick={toggleFullscreen}
              className="p-1.5 rounded-lg text-slate-400 hover:text-white hover:bg-slate-800 transition-colors"
              title="Toggle Fullscreen"
              aria-label="Toggle Fullscreen"
            >
              <Maximize className="w-4 h-4" />
            </button>
          </div>
        </div>
      </div>
    </dialog>
  );
};

export default StreamPlayerModal;

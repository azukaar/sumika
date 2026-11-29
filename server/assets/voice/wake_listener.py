#!/usr/bin/env python3
import argparse
import os
import time
import numpy as np
import threading
import sys
import select
import json
import io
import wave
from collections import deque
from enum import Enum

# pip install openwakeword faster-whisper librosa
print("[wake_listener] Loading models...", file=sys.stderr, flush=True)
from openwakeword.model import Model
import librosa
# faster_whisper is imported lazily in SpeechProcessor: not needed with --wake-only
print("[wake_listener] Models loaded", file=sys.stderr, flush=True)

FRAME_MS = 80                   # preferred frame duration
SR = 16000                      # Hz
SAMPLE_BYTES = 2                # 16-bit
FRAME_BYTES = int(SR * (FRAME_MS/1000.0) * SAMPLE_BYTES)  # 2560 bytes
WAV_HEADER = 44                 # bytes

# Transcription settings
MAX_AUDIO_SECONDS = 10          # Max audio to buffer for transcription
SILENCE_TIMEOUT_MS = 1000       # Silence duration to trigger transcription
AUDIO_BUFFER_SIZE = int(SR * MAX_AUDIO_SECONDS * SAMPLE_BYTES)  # bytes

class ListenerState(Enum):
    WAKE_WORD_DETECTION = "wake_detection"
    LISTENING_FOR_SPEECH = "listening"
    PROCESSING_SPEECH = "processing"


class RestartableFileReader:
    def __init__(self, path):
        self.path = path
        self.f = None
        self.leftover = b''
        self.restart_requested = False
        self.on_restart = None
        self.open_file()
    
    def open_file(self):
        if self.f:
            self.f.close()
        self.f = open(self.path, 'rb', buffering=0)
        self.f.seek(WAV_HEADER)
        self.leftover = b''
        self.restart_requested = False
    
    def request_restart(self):
        self.restart_requested = True
    
    def read_frame(self):
        """Read one 80ms frame, returns None if restart requested"""
        if self.restart_requested:
            restart_event = {
                "type": "info",
                "message": "File reader restarted",
                "timestamp": time.time()
            }
            print(json.dumps(restart_event), flush=True)
            self.open_file()
            if self.on_restart:
                self.on_restart()
            
            # Send listening_start event after restart to track restart time
            listening_restart_event = {
                "type": "listening_start",
                "message": "Resumed listening after file restart",
                "timestamp": time.time()
            }
            print(json.dumps(listening_restart_event), flush=True)
            return None
            
        chunk = self.f.read(FRAME_BYTES - len(self.leftover))
        if not chunk:
            time.sleep(0.03)
            return None
            
        buf = self.leftover + chunk
        if len(buf) < FRAME_BYTES:
            self.leftover = buf
            return None
            
        frame = buf[:FRAME_BYTES]
        self.leftover = buf[FRAME_BYTES:]
        return np.frombuffer(frame, dtype=np.int16)

class SpeechProcessor:
    def __init__(self, whisper_model="base", device="cpu", compute_type="int8"):
        """whisper_model=None disables local transcription (wake-only mode)."""
        self.whisper_model = None
        if whisper_model:
            from faster_whisper import WhisperModel
            self.whisper_model = WhisperModel(whisper_model, device=device, compute_type=compute_type)
        self.audio_buffer = deque(maxlen=int(AUDIO_BUFFER_SIZE // FRAME_BYTES))
        self.state = ListenerState.WAKE_WORD_DETECTION
        self.silence_start_time = None
        self.last_speech_time = None
        self.last_transcription_time = None
        self.cooldown_period = 1.0  # 1 seconds cooldown after transcription
    
    def add_audio_frame(self, samples):
        """Add audio frame to buffer when in listening state"""
        if self.state == ListenerState.LISTENING_FOR_SPEECH:
            self.audio_buffer.append(samples)
            
            # Librosa-based audio analysis
            audio_float = samples.astype(np.float32) / 32768.0
            current_time = time.time()
            
            # Use librosa for RMS energy calculation
            rms = librosa.feature.rms(y=audio_float, frame_length=len(audio_float), hop_length=len(audio_float))[0][0]
            
            # Use librosa for spectral centroid (helps distinguish speech from noise)
            spectral_centroid = librosa.feature.spectral_centroid(y=audio_float, sr=SR)[0][0]
            
            # Use librosa for zero crossing rate (helps identify speech characteristics)
            zcr = librosa.feature.zero_crossing_rate(y=audio_float)[0][0]
            
            # Dynamic threshold based on recent audio levels
            if not hasattr(self, 'recent_features'):
                self.recent_features = deque(maxlen=50)  # Keep last 50 frames (~4 seconds)
            
            features = {
                'rms': rms,
                'spectral_centroid': spectral_centroid,
                'zcr': zcr
            }
            self.recent_features.append(features)
            
            # Calculate adaptive thresholds
            if len(self.recent_features) > 10:
                recent_rms = [f['rms'] for f in list(self.recent_features)]
                recent_zcr = [f['zcr'] for f in list(self.recent_features)]
                
                avg_rms = np.mean(recent_rms)
                std_rms = np.std(recent_rms)
                avg_zcr = np.mean(recent_zcr)
                
                # More sophisticated silence detection
                rms_threshold = max(avg_rms * 0.25, 0.01)  # 25% of average RMS, min 0.01
                zcr_threshold = avg_zcr * 1.5  # High ZCR might indicate noise
                
                # Consider silent if RMS is low AND ZCR is not too high (not noisy)
                is_silent = (rms < rms_threshold) and (zcr < zcr_threshold)
            else:
                # Initial thresholds during calibration
                rms_threshold = 0.02
                zcr_threshold = 0.1
                is_silent = rms < rms_threshold
            
            # Debug logging every 1 second (12.5 frames at 80ms each)
            if not hasattr(self, 'debug_counter'):
                self.debug_counter = 0
            self.debug_counter += 1
            
            if self.debug_counter % 12 == 0:  # Every ~1 second
                debug_event = {
                    "type": "audio_debug",
                    "message": f"RMS: {rms:.3f} (thresh: {rms_threshold:.3f}), ZCR: {zcr:.3f}, SC: {spectral_centroid:.0f}Hz, Silent: {is_silent}",
                    "timestamp": time.time()
                }
                print(json.dumps(debug_event), flush=True)
            
            if is_silent:
                if self.silence_start_time is None:
                    self.silence_start_time = current_time
                elif (current_time - self.silence_start_time) * 1000 > SILENCE_TIMEOUT_MS:
                    # Silence detected for too long, process audio
                    silence_event = {
                        "type": "silence_detected",
                        "message": f"Silence detected after {SILENCE_TIMEOUT_MS}ms (RMS: {rms:.3f} < {rms_threshold:.3f}, ZCR: {zcr:.3f}), starting transcription...",
                        "timestamp": time.time()
                    }
                    print(json.dumps(silence_event), flush=True)
                    return self.process_buffered_audio()
            else:
                # Speech detected, reset silence timer
                self.silence_start_time = None
                self.last_speech_time = current_time
            
            # Check for max buffer size
            if len(self.audio_buffer) >= self.audio_buffer.maxlen - 10:
                max_buffer_event = {
                    "type": "max_buffer_reached",
                    "message": f"Max buffer size reached ({MAX_AUDIO_SECONDS}s), starting transcription...",
                    "timestamp": time.time()
                }
                print(json.dumps(max_buffer_event), flush=True)
                return self.process_buffered_audio()
        
        return None
    
    def start_listening(self):
        """Start listening for speech after wake word"""
        self.state = ListenerState.LISTENING_FOR_SPEECH
        self.audio_buffer.clear()
        self.silence_start_time = None
        self.last_speech_time = time.time()
        
        return {
            "type": "listening_start",
            "timestamp": time.time()
        }
    
    def process_buffered_audio(self):
        """Process buffered audio with Whisper"""
        if len(self.audio_buffer) == 0:
            self.state = ListenerState.WAKE_WORD_DETECTION
            return None
            
        self.state = ListenerState.PROCESSING_SPEECH
        
        # Convert buffer to numpy array
        audio_data = np.concatenate(list(self.audio_buffer))
        audio_duration = len(audio_data) / SR
        
        # Convert to float32 and normalize
        audio_float = audio_data.astype(np.float32) / 32768.0
        
        # Start timing
        start_time = time.time()
        
        try:
            # Transcribe with VAD
            segments, _ = self.whisper_model.transcribe(
                audio_float,
                vad_filter=True,
                vad_parameters=dict(min_silence_duration_ms=SILENCE_TIMEOUT_MS),
                language="en"  # You can make this configurable
            )
            
            # Combine all segments
            transcription = " ".join([segment.text.strip() for segment in segments])
            
            # Calculate processing time
            processing_time = time.time() - start_time
            
            result = {
                "type": "transcription",
                "text": transcription,
                "audio_duration": round(audio_duration, 2),
                "processing_time": round(processing_time, 3),
                "timestamp": time.time()
            }
            
        except Exception as e:
            processing_time = time.time() - start_time
            result = {
                "type": "error",
                "message": f"Transcription failed: {str(e)}",
                "processing_time": round(processing_time, 3),
                "timestamp": time.time()
            }
        
        # Reset to wake word detection
        self.state = ListenerState.WAKE_WORD_DETECTION
        self.audio_buffer.clear()
        self.last_transcription_time = time.time()
        
        # Clear any internal state
        self.recent_features = deque(maxlen=50) if hasattr(self, 'recent_features') else None
        self.debug_counter = 0 if hasattr(self, 'debug_counter') else None
        self.cooldown_logged = False  # Reset cooldown logging flag
        
        # Send cooldown start event
        cooldown_event = {
            "type": "info",
            "message": f"Starting {self.cooldown_period}s cooldown to prevent false wake word triggers",
            "timestamp": time.time()
        }
        print(json.dumps(cooldown_event), flush=True)
        
        return result
    
    def is_in_cooldown(self):
        """Check if we're in cooldown period after transcription"""
        if self.last_transcription_time is None:
            return False
        return (time.time() - self.last_transcription_time) < self.cooldown_period

class TriggerRecorder:
    """Keeps the last few seconds of audio and saves them whenever the wake word fires,
    so false triggers can be listened to and re-scored offline."""

    PRE_ROLL_SECONDS = 4
    MAX_CLIPS = 100

    def __init__(self, out_dir):
        self.out_dir = out_dir
        n = int(self.PRE_ROLL_SECONDS * 1000 / FRAME_MS)
        self.frames = deque(maxlen=n)
        self.scores = deque(maxlen=n)
        self.vad_scores = deque(maxlen=n)
        if out_dir:
            os.makedirs(out_dir, exist_ok=True)

    def add(self, samples, score, vad_score=None):
        """score/vad_score are None for frames that were not scored (e.g. while listening)."""
        self.frames.append(samples)
        self.scores.append(None if score is None else round(float(score), 4))
        self.vad_scores.append(None if vad_score is None else round(float(vad_score), 3))

    def clear(self):
        self.frames.clear()
        self.scores.clear()
        self.vad_scores.clear()

    def save(self, label, score, threshold, kind="trigger", extra=None):
        """kind is "trigger" for real activations or "blocked-<reason>" for ones the gate rejected."""
        if not self.out_dir or not self.frames:
            return None
        try:
            ts = time.time()
            base = time.strftime("%Y%m%d-%H%M%S", time.localtime(ts)) + f"-{int(ts * 1000) % 1000:03d}_{score:.2f}_{kind}"
            wav_path = os.path.join(self.out_dir, base + ".wav")
            with wave.open(wav_path, "wb") as w:
                w.setnchannels(1)
                w.setsampwidth(SAMPLE_BYTES)
                w.setframerate(SR)
                w.writeframes(np.concatenate(list(self.frames)).astype(np.int16).tobytes())
            with open(os.path.join(self.out_dir, base + ".json"), "w") as f:
                json.dump({
                    "timestamp": ts,
                    "kind": kind,
                    "label": label,
                    "score": round(float(score), 4),
                    "threshold": threshold,
                    **(extra or {}),
                    "frame_ms": FRAME_MS,
                    "frame_scores": list(self.scores),  # one per frame of the wav, oldest first
                    "frame_vad": list(self.vad_scores),  # VAD window score used by the gate, per frame
                }, f)
            self._prune()
            return wav_path
        except Exception as e:
            print(f"[trigger_recorder] save failed: {e}", file=sys.stderr, flush=True)
            return None

    def _prune(self):
        clips = sorted(f for f in os.listdir(self.out_dir) if f.endswith(".wav"))
        for old in clips[:-self.MAX_CLIPS]:
            for ext in (".wav", ".json"):
                try:
                    os.remove(os.path.join(self.out_dir, old[:-4] + ext))
                except FileNotFoundError:
                    pass


class WakeGate:
    """Decides when a raw wake word score counts as a real trigger.

    A trigger needs `patience` consecutive frames >= threshold AND speech detected by Silero VAD
    shortly before (same window openWakeWord uses for its own vad_threshold). Done here instead of
    via Model(vad_threshold=..)/predict(patience=..) so raw scores stay visible for blocked triggers,
    and because openWakeWord's patience stores zeroed scores in its history and can never fire."""

    def __init__(self, threshold, patience, vad_threshold):
        self.threshold = threshold
        self.patience = max(1, int(patience))
        self.vad_threshold = vad_threshold
        self.vad = None
        if vad_threshold > 0:
            from openwakeword.vad import VAD
            self.vad = VAD()
        self.reset()

    def reset(self):
        self.streak = 0
        self.streak_peak = 0.0
        self.streak_label = None
        self.streak_vad_max = 0.0
        if self.vad is not None:
            self.vad.reset_states()
            self.vad.prediction_buffer.clear()

    def feed_vad(self, samples):
        """Run VAD on this frame; returns speech score for the window 0.32-0.56 s ago (None if disabled)."""
        if self.vad is None:
            return None
        self.vad(samples)
        window = list(self.vad.prediction_buffer)[-7:-4]
        return float(np.max(window)) if window else 0.0

    def step(self, label, score, vad_score):
        """Returns ("trigger", info), ("blocked", info) or (None, None)."""
        vad_ok = vad_score is None or vad_score >= self.vad_threshold
        if score >= self.threshold:
            self.streak += 1
            if score >= self.streak_peak:
                self.streak_peak, self.streak_label = float(score), label
            if vad_score is not None:
                self.streak_vad_max = max(self.streak_vad_max, vad_score)
            if self.streak >= self.patience and vad_ok:
                info = self._info()
                self._clear_streak()
                return "trigger", info
            return None, None
        if self.streak == 0:
            return None, None
        # Streak above threshold ended without triggering
        info = self._info()
        reasons = []
        if self.streak < self.patience:
            reasons.append("patience")
        if self.vad is not None and (self.streak >= self.patience or self.streak_vad_max < self.vad_threshold):
            reasons.append("vad")
        info["reason"] = "+".join(reasons) or "unknown"
        self._clear_streak()
        return "blocked", info

    def _info(self):
        return {"label": self.streak_label, "score": self.streak_peak, "frames_above": self.streak,
                "vad_max": None if self.vad is None else round(self.streak_vad_max, 3)}

    def _clear_streak(self):
        self.streak = 0
        self.streak_peak = 0.0
        self.streak_label = None
        self.streak_vad_max = 0.0


def tail_wav_bytes(reader):
    """Yield successive 80 ms chunks using RestartableFileReader"""
    while True:
        samples = reader.read_frame()
        if samples is not None:
            yield samples


def stdin_monitor(reader):
    """Monitor stdin for restart commands"""
    # print("[stdin_monitor] Starting stdin monitor thread", file=sys.stderr)
    while True:
        try:
            # Use blocking read for both Windows and Unix
            # This works better with piped stdin from subprocess
            line = sys.stdin.readline()
            if not line:  # EOF
                # print("[stdin_monitor] EOF reached, exiting monitor", file=sys.stderr)
                break
            line = line.strip()
            # print(f"[stdin_monitor] Received: '{line}'", file=sys.stderr)
            if line == "RESTART":
                # print("[stdin_monitor] Restart command received", file=sys.stderr)
                reader.request_restart()
        except Exception as e:
            print(f"[stdin_monitor] Error: {e}", file=sys.stderr)
            time.sleep(1)

def main():
    print("Starting wake word listener...")
    
    ap = argparse.ArgumentParser()
    ap.add_argument('--file', required=True, help='Path to audio.wav written by Go')
    ap.add_argument('--threshold', type=float, default=0.6, help='Activation threshold')
    ap.add_argument('--vad', type=float, default=0.5, help='Silero VAD speech score required to accept a wake word (0..1, <=0 disables)')
    # sumika-model peaks for a single 80ms frame on real wake words too, so patience > 1 blocks them; keep at 1 unless the model changes
    ap.add_argument('--patience', type=int, default=1, help='Consecutive 80ms frames above threshold required to trigger')
    ap.add_argument('--model', action='append', default=["sumika-model.onnx"], help='Optional paths or names of wakeword models to load')
    ap.add_argument('--whisper-model', default="base", help='Whisper model to use (tiny, base, small, medium, large-v1, large-v2, large-v3, turbo)')
    ap.add_argument('--whisper-device', default="cpu", help='Device for Whisper (cpu/cuda)')
    ap.add_argument('--compute-type', default="int8", help='Compute type for Whisper (int8, int16, float16, float32)')
    ap.add_argument('--wake-only', action='store_true',
                    help='Only report wake words; skip local Whisper transcription (the conversation is handled elsewhere, e.g. OpenAI Realtime)')
    ap.add_argument('--trigger-dir', default="", help='If set, save a clip of the audio leading up to each wake word trigger here')
    args = ap.parse_args()

    if not os.path.exists(args.file):
        raise SystemExit(f"{args.file} does not exist yet")

    print("[wake_listener] Downloading/checking wake word models...", file=sys.stderr, flush=True)
    import openwakeword
    openwakeword.utils.download_models()
    print("[wake_listener] Wake word models ready", file=sys.stderr, flush=True)

    # Convert model filenames to full paths if they exist in the script directory
    script_dir = os.path.dirname(os.path.abspath(__file__))
    resolved_models = []
    for model in args.model:
        # If it's just a filename, check if it exists in the script directory
        if not os.path.sep in model and not os.path.isabs(model):
            script_model_path = os.path.join(script_dir, model)
            if os.path.exists(script_model_path):
                resolved_models.append(script_model_path)
                print(f"Found model file: {script_model_path}")
            else:
                # Keep original name (might be a built-in model)
                resolved_models.append(model)
        else:
            resolved_models.append(model)
    
    args.model = resolved_models

    print("Loading openWakeWord models with arguments:")
    for model in args.model:
        print(f" - {model}")

    print("[wake_listener] Loading wake word model...", file=sys.stderr, flush=True)
    wake_model = Model(
        wakeword_models=args.model if args.model else None,
        # vad_threshold=None if args.vad < 0 else float(args.vad),
        enable_speex_noise_suppression=False,
        inference_framework="onnx", # for windows
    )
    print("[wake_listener] Wake word model loaded", file=sys.stderr, flush=True)

    if args.wake_only:
        print("[wake_listener] Wake-only mode: local Whisper transcription disabled", file=sys.stderr, flush=True)
    else:
        print(f"[wake_listener] Loading Whisper model '{args.whisper_model}' on {args.whisper_device}...", file=sys.stderr, flush=True)
    speech_processor = SpeechProcessor(
        whisper_model=None if args.wake_only else args.whisper_model,
        device=args.whisper_device,
        compute_type=args.compute_type
    )
    if not args.wake_only:
        print("[wake_listener] Whisper model loaded", file=sys.stderr, flush=True)

    # Create file reader and start stdin monitor
    reader = RestartableFileReader(args.file)
    trigger_recorder = TriggerRecorder(args.trigger_dir)
    wake_gate = WakeGate(args.threshold, args.patience, args.vad)
    print(f"[wake_listener] Wake gate: threshold={args.threshold} patience={wake_gate.patience} "
          f"vad={'off' if wake_gate.vad is None else args.vad}", file=sys.stderr, flush=True)

    def on_reader_restart():
        trigger_recorder.clear()
        wake_gate.reset()
        wake_model.reset()  # don't carry audio context from before the restart into new detections
    reader.on_restart = on_reader_restart
    if args.trigger_dir:
        print(f"[wake_listener] Saving wake trigger clips to {args.trigger_dir}", file=sys.stderr, flush=True)
    print("[main] Starting stdin monitor thread", file=sys.stderr)
    stdin_thread = threading.Thread(target=stdin_monitor, args=(reader,), daemon=True)
    stdin_thread.start()
    print(f"[main] stdin monitor thread started, is_alive={stdin_thread.is_alive()}", file=sys.stderr)

    print("Listening for wake words… (Ctrl+C to exit)")
    for samples in tail_wav_bytes(reader):
        # Process audio with speech processor (handles buffering when in listening state)
        transcription_result = speech_processor.add_audio_frame(samples)
        if transcription_result:
            print(json.dumps(transcription_result), flush=True)
            # Reset wake word model's internal buffers so it can detect immediately
            wake_model.reset()
            wake_gate.reset()

        if speech_processor.state != ListenerState.WAKE_WORD_DETECTION:
            trigger_recorder.add(samples, None)

        # Only check for wake words when in wake word detection state and not in cooldown
        if speech_processor.state == ListenerState.WAKE_WORD_DETECTION and not speech_processor.is_in_cooldown():
            # NOTE: openWakeWord accepts 16 kHz 16-bit PCM frames; multiples of 80 ms recommended.
            preds = wake_model.predict(samples)
            vad_score = wake_gate.feed_vad(samples)
            # preds is typically a dict {label: score} or a list of such dicts per frame
            # Normalize to a dict for this simple demo
            if isinstance(preds, dict):
                frame_scores = preds
            else:
                # If list-like, take last frame's dict
                try:
                    frame_scores = preds[-1]
                except Exception:
                    trigger_recorder.add(samples, None, vad_score)
                    continue
            if not frame_scores:
                trigger_recorder.add(samples, None, vad_score)
                continue

            label, score = max(frame_scores.items(), key=lambda kv: kv[1])
            trigger_recorder.add(samples, score, vad_score)

            decision, info = wake_gate.step(str(label), float(score), vad_score)
            gate_extra = {"patience": wake_gate.patience,
                          "vad_threshold": args.vad if wake_gate.vad is not None else None}
            if decision == "trigger":
                if args.wake_only:
                    # Conversation happens elsewhere: stay in wake detection, with the usual cooldown
                    speech_processor.last_transcription_time = time.time()
                else:
                    # Wake word detected, start listening for speech
                    listening_event = speech_processor.start_listening()
                    print(json.dumps(listening_event), flush=True)

                wake_event = {
                    "type": "wakeword",
                    "label": info["label"],
                    "score": round(info["score"], 3),
                    "frames_above": info["frames_above"],
                    "vad_max": info["vad_max"],
                    "timestamp": time.time()
                }
                clip_path = trigger_recorder.save(info["label"], info["score"], args.threshold,
                                                  kind="trigger", extra={**info, **gate_extra})
                if clip_path:
                    wake_event["clip"] = clip_path
                print(json.dumps(wake_event), flush=True)
                wake_gate.reset()
            elif decision == "blocked":
                # Above threshold but rejected by patience/VAD: keep the clip to check the gate isn't eating real wake words
                blocked_event = {
                    "type": "wake_blocked",
                    "label": info["label"],
                    "score": round(info["score"], 3),
                    "message": f"reason={info['reason']} frames_above={info['frames_above']} vad_max={info['vad_max']}",
                    "timestamp": time.time()
                }
                clip_path = trigger_recorder.save(info["label"], info["score"], args.threshold,
                                                  kind=f"blocked-{info['reason']}", extra={**info, **gate_extra})
                if clip_path:
                    blocked_event["clip"] = clip_path
                print(json.dumps(blocked_event), flush=True)
        elif speech_processor.state == ListenerState.WAKE_WORD_DETECTION and speech_processor.is_in_cooldown():
            # During cooldown, still feed frames to wake word model to clear its internal state
            # but ignore the results to prevent false triggers. Keep VAD history warm too.
            _ = wake_model.predict(samples)
            trigger_recorder.add(samples, None, wake_gate.feed_vad(samples))


if __name__ == "__main__":
    main()

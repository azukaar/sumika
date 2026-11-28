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
from faster_whisper import WhisperModel
import librosa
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
        if out_dir:
            os.makedirs(out_dir, exist_ok=True)

    def add(self, samples, score):
        """score is None for frames the wake model did not score (e.g. while listening)."""
        self.frames.append(samples)
        self.scores.append(None if score is None else round(float(score), 4))

    def clear(self):
        self.frames.clear()
        self.scores.clear()

    def save(self, label, score, threshold):
        if not self.out_dir or not self.frames:
            return None
        try:
            ts = time.time()
            base = time.strftime("%Y%m%d-%H%M%S", time.localtime(ts)) + f"-{int(ts * 1000) % 1000:03d}_{score:.2f}"
            wav_path = os.path.join(self.out_dir, base + ".wav")
            with wave.open(wav_path, "wb") as w:
                w.setnchannels(1)
                w.setsampwidth(SAMPLE_BYTES)
                w.setframerate(SR)
                w.writeframes(np.concatenate(list(self.frames)).astype(np.int16).tobytes())
            with open(os.path.join(self.out_dir, base + ".json"), "w") as f:
                json.dump({
                    "timestamp": ts,
                    "label": label,
                    "score": round(float(score), 4),
                    "threshold": threshold,
                    "frame_ms": FRAME_MS,
                    "frame_scores": list(self.scores),  # one per frame of the wav, oldest first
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
    ap.add_argument('--vad', type=float, default=-1.0, help='Set >=0.0 to enable VAD gate (0..1)')
    ap.add_argument('--model', action='append', default=["sumika-model.onnx"], help='Optional paths or names of wakeword models to load')
    ap.add_argument('--whisper-model', default="base", help='Whisper model to use (tiny, base, small, medium, large-v1, large-v2, large-v3, turbo)')
    ap.add_argument('--whisper-device', default="cpu", help='Device for Whisper (cpu/cuda)')
    ap.add_argument('--compute-type', default="int8", help='Compute type for Whisper (int8, int16, float16, float32)')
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

    print(f"[wake_listener] Loading Whisper model '{args.whisper_model}' on {args.whisper_device}...", file=sys.stderr, flush=True)
    speech_processor = SpeechProcessor(
        whisper_model=args.whisper_model,
        device=args.whisper_device,
        compute_type=args.compute_type
    )
    print("[wake_listener] Whisper model loaded", file=sys.stderr, flush=True)

    # Create file reader and start stdin monitor
    reader = RestartableFileReader(args.file)
    trigger_recorder = TriggerRecorder(args.trigger_dir)
    reader.on_restart = trigger_recorder.clear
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
        
        if speech_processor.state != ListenerState.WAKE_WORD_DETECTION:
            trigger_recorder.add(samples, None)

        # Only check for wake words when in wake word detection state and not in cooldown
        if speech_processor.state == ListenerState.WAKE_WORD_DETECTION and not speech_processor.is_in_cooldown():
            # NOTE: openWakeWord accepts 16 kHz 16-bit PCM frames; multiples of 80 ms recommended.
            preds = wake_model.predict(samples)
            # preds is typically a dict {label: score} or a list of such dicts per frame
            # Normalize to a dict for this simple demo
            if isinstance(preds, dict):
                frame_scores = preds
            else:
                # If list-like, take last frame's dict
                try:
                    frame_scores = preds[-1]
                except Exception:
                    trigger_recorder.add(samples, None)
                    continue

            trigger_recorder.add(samples, max(frame_scores.values(), default=0.0))

            # Send any activations above threshold as JSON
            triggered = [(k, v) for k, v in frame_scores.items() if v >= args.threshold]
            if triggered:
                for label, score in triggered:
                    # Wake word detected, start listening for speech
                    listening_event = speech_processor.start_listening()
                    print(json.dumps(listening_event), flush=True)

                    wake_event = {
                        "type": "wakeword",
                        "label": str(label),
                        "score": round(float(score), 3),
                        "timestamp": time.time()
                    }
                    clip_path = trigger_recorder.save(str(label), float(score), args.threshold)
                    if clip_path:
                        wake_event["clip"] = clip_path
                    print(json.dumps(wake_event), flush=True)
                    break  # Only process first wake word detection
        elif speech_processor.state == ListenerState.WAKE_WORD_DETECTION and speech_processor.is_in_cooldown():
            # During cooldown, still feed frames to wake word model to clear its internal state
            # but ignore the results to prevent false triggers
            _ = wake_model.predict(samples)
            trigger_recorder.add(samples, None)


if __name__ == "__main__":
    main()

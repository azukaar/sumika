package services

import (
    "bufio"
    "encoding/binary"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "os"
    "os/exec"
    "path/filepath"
    "strings"
    "sync"
    "sync/atomic"
    "time"

    malgo "github.com/gen2brain/malgo"
    "github.com/azukaar/sumika/server/config"
    "github.com/azukaar/sumika/server/utils"
    "github.com/azukaar/sumika/server/types"
)

const (
    sampleRate    = 16000
    channels      = 1
    bitsPerSample = 16
    wavHeaderLen  = 44
    resetInterval = 10 * time.Minute
)

// Shared malgo context for audio — avoids ALSA poll() failures from concurrent contexts
var (
    sharedAudioCtx      *malgo.AllocatedContext
    sharedAudioCtxMutex sync.RWMutex
)

// VoiceRunner manages voice recognition with configurable callbacks
type VoiceRunner struct {
    config    types.VoiceConfig
    callbacks types.VoiceCallbacks
    stopChan  chan bool
    running   bool
    mutex     sync.RWMutex

    activeSession *OpenAISession // non-nil during an OpenAI Realtime conversation
    sessionMutex  sync.RWMutex
}

type PythonEvent struct {
    Type           string  `json:"type"`
    Label          string  `json:"label,omitempty"`
    Score          float64 `json:"score,omitempty"`
    Message        string  `json:"message,omitempty"`
    Text           string  `json:"text,omitempty"`
    AudioDuration  float64 `json:"audio_duration,omitempty"`
    ProcessingTime float64 `json:"processing_time,omitempty"`
    Clip           string  `json:"clip,omitempty"`
    Timestamp      float64 `json:"timestamp"`
}

// findAudioDevice finds the configured audio device.
// The name is matched first because ALSA ids (":1,0") follow card numbering, which changes when
// USB devices are replugged; if a name is stored but that device is absent we refuse to fall back
// to the id, since that id may now belong to another device (e.g. the speaker instead of the mic).
// Without a stored name (older configs, env overrides) the id is matched, then tried as a name.
func findAudioDevice(ctx *malgo.AllocatedContext, deviceIDStr, deviceName string, deviceType malgo.DeviceType) (*malgo.DeviceInfo, error) {
    if (deviceIDStr == "default" || deviceIDStr == "") && deviceName == "" {
        return nil, errors.New("default device")
    }

    devices, err := ctx.Devices(deviceType)
    if err != nil {
        return nil, err
    }

    if deviceName != "" {
        for _, device := range devices {
            if device.Name() == deviceName {
                return &device, nil
            }
        }
        return nil, fmt.Errorf("device %q not connected", deviceName)
    }

    for _, device := range devices {
        if fmt.Sprintf("%v", device.ID) == deviceIDStr {
            return &device, nil
        }
    }

    // Allow SUMIKA_INPUT_DEVICE / SUMIKA_OUTPUT_DEVICE to name a device, e.g. "TONOR"
    for _, device := range devices {
        if strings.Contains(strings.ToLower(device.Name()), strings.ToLower(deviceIDStr)) {
            return &device, nil
        }
    }

    return nil, errors.New("device not found")
}

// CurrentDeviceID returns the id the named device has right now, or fallbackID if it is not connected.
func CurrentDeviceID(deviceName, fallbackID string, capture bool) string {
    if deviceName == "" {
        return fallbackID
    }
    var devices []types.AudioDevice
    var err error
    if capture {
        devices, err = getAudioInputDevices()
    } else {
        devices, err = getAudioOutputDevices()
    }
    if err != nil {
        return fallbackID
    }
    for _, d := range devices {
        if d.ID != "default" && d.Name == deviceName {
            return d.ID
        }
    }
    return fallbackID
}

// DeviceNameForID returns the name of the device currently at deviceID, or fallbackName if none is.
func DeviceNameForID(deviceID, fallbackName string, capture bool) string {
    if deviceID == "" || deviceID == "default" {
        return ""
    }
    var devices []types.AudioDevice
    var err error
    if capture {
        devices, err = getAudioInputDevices()
    } else {
        devices, err = getAudioOutputDevices()
    }
    if err != nil {
        return fallbackName
    }
    for _, d := range devices {
        if d.ID == deviceID {
            return d.Name
        }
    }
    return fallbackName
}

// getExecutableDir returns the directory of the current executable
func getExecutableDir() (string, error) {
    exePath, err := os.Executable()
    if err != nil {
        return "", err
    }
    // Resolve any symlinks
    exePath, err = filepath.EvalSymlinks(exePath)
    if err != nil {
        return "", err
    }
    return filepath.Dir(exePath), nil
}

// buildPath constructs a path relative to the executable directory
func buildPath(relativePath string) string {
    execDir, err := getExecutableDir()
    if err != nil {
        utils.Warn(fmt.Sprintf("Failed to get executable directory, using relative path: %v", err))
        return relativePath
    }
    return filepath.Join(execDir, relativePath)
}

// buildAssetPath constructs a path for assets in the assets/voice directory
func buildAssetPath(filename string) string {
    return buildPath(filepath.Join("assets", "voice", filename))
}

// ListAudioInputDevices enumerates and displays all available audio input devices
func ListAudioInputDevices() error {
    utils.Debug("Enumerating available audio input devices...")
    
    ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, func(message string) {
        // Silent callback for device enumeration
    })
    if err != nil {
        return err
    }
    defer func() {
        _ = ctx.Uninit()
        ctx.Free()
    }()

    devices, err := ctx.Devices(malgo.Capture)
    if err != nil {
        return err
    }

    if len(devices) == 0 {
        utils.Warn("No audio input devices found")
        return nil
    }

    utils.Debug(fmt.Sprintf("Found %d audio input device(s)", len(devices)))
    for i, device := range devices {
        info, err := ctx.DeviceInfo(malgo.Capture, device.ID, malgo.Shared)
        if err != nil {
            utils.Debug(fmt.Sprintf("[%d] %s (ID: %v) - Error getting info: %v", i, device.Name(), device.ID, err))
            continue
        }

        utils.Debug(fmt.Sprintf("[%d] %s", i, device.Name()))
        if info.IsDefault == 1 {
            utils.Debug(fmt.Sprintf("    Default device: %s", device.Name()))
        }
    }
    
    return nil
}

// PlayWAVFile plays a WAV file using malgo
func PlayWAVFile(filename string) error {
    // Read WAV file
    file, err := os.Open(filename)
    if err != nil {
        return err
    }
    defer file.Close()

    // Read WAV header to extract format information
    header := make([]byte, 44)
    if _, err := file.Read(header); err != nil {
        return err
    }

    // Parse WAV header to get format information
    // WAV header format: https://docs.fileformat.com/audio/wav/
    numChannels := binary.LittleEndian.Uint16(header[22:24])
    sampleRate := binary.LittleEndian.Uint32(header[24:28])
    bitsPerSample := binary.LittleEndian.Uint16(header[34:36])
    
    utils.Debug(fmt.Sprintf("WAV file format: %d Hz, %d channels, %d-bit", sampleRate, numChannels, bitsPerSample))

    // Read audio data
    audioData, err := io.ReadAll(file)
    if err != nil {
        return err
    }

    if len(audioData) == 0 {
        return nil // Empty file
    }

    // Reuse the shared malgo context if available (avoids ALSA poll() failures
    // from concurrent contexts when capture is active)
    sharedAudioCtxMutex.RLock()
    shared := sharedAudioCtx
    sharedAudioCtxMutex.RUnlock()

    var ctx *malgo.AllocatedContext
    if shared != nil {
        ctx = shared
    } else {
        var err2 error
        ctx, err2 = malgo.InitContext(nil, malgo.ContextConfig{}, func(message string) {
            // Silent callback
        })
        if err2 != nil {
            return err2
        }
        defer func() {
            _ = ctx.Uninit()
            ctx.Free()
        }()
    }

    // Setup playback device config
    deviceConfig := malgo.DefaultDeviceConfig(malgo.Playback)
    
    // Get voice config and set specific output device if configured
    cfg := config.GetConfig()
    if (cfg.Voice.OutputDevice != "default" && cfg.Voice.OutputDevice != "") || cfg.Voice.OutputDeviceName != "" {
        utils.Debug(fmt.Sprintf("Using configured output device: %s (%s)", cfg.Voice.OutputDeviceName, cfg.Voice.OutputDevice))
        if deviceInfo, err := findAudioDevice(ctx, cfg.Voice.OutputDevice, cfg.Voice.OutputDeviceName, malgo.Playback); err == nil {
            deviceConfig.Playback.DeviceID = deviceInfo.ID.Pointer()
            utils.Debug(fmt.Sprintf("Found and configured output device: %s", deviceInfo.Name()))
        } else {
            utils.Warn(fmt.Sprintf("Failed to find output device '%s', using default: %v", cfg.Voice.OutputDevice, err))
        }
    }
    
    // Configure device based on WAV file format
    deviceConfig.Playback.Channels = uint32(numChannels)
    deviceConfig.SampleRate = sampleRate
    
    // Set format based on bits per sample
    switch bitsPerSample {
    case 16:
        deviceConfig.Playback.Format = malgo.FormatS16
    case 24:
        deviceConfig.Playback.Format = malgo.FormatS24
    case 32:
        deviceConfig.Playback.Format = malgo.FormatS32
    default:
        utils.Warn(fmt.Sprintf("Unsupported bit depth %d, using S16", bitsPerSample))
        deviceConfig.Playback.Format = malgo.FormatS16
    }

    var playbackPos int
    finished := make(chan bool)

    onSendFrames := func(pOutputSample []byte, pInputSample []byte, frameCount uint32) {
        bytesPerSample := int(bitsPerSample / 8)
        bytesToCopy := int(frameCount) * int(numChannels) * bytesPerSample
        if playbackPos+bytesToCopy > len(audioData) {
            bytesToCopy = len(audioData) - playbackPos
        }

        if bytesToCopy > 0 {
            copy(pOutputSample, audioData[playbackPos:playbackPos+bytesToCopy])
            playbackPos += bytesToCopy
        }

        // Fill remaining with silence
        for i := bytesToCopy; i < len(pOutputSample); i++ {
            pOutputSample[i] = 0
        }

        // Check if we've finished playing
        if playbackPos >= len(audioData) {
            select {
            case finished <- true:
            default:
            }
        }
    }

    deviceCallbacks := malgo.DeviceCallbacks{
        Data: onSendFrames,
    }

    playbackDevice, err := malgo.InitDevice(ctx.Context, deviceConfig, deviceCallbacks)
    if err != nil {
        return err
    }
    defer playbackDevice.Uninit()

    if err := playbackDevice.Start(); err != nil {
        return err
    }

    // Wait for playback to finish or timeout
    select {
    case <-finished:
        // Playback finished
    case <-time.After(5 * time.Second):
        // Timeout after 5 seconds
    }

    _ = playbackDevice.Stop()
    return nil
}

// PlayAudioFile plays a WAV file in a separate goroutine to avoid blocking
func PlayAudioFile(filename string) {
    go func() {
        fullPath := buildAssetPath(filename)
        if err := PlayWAVFile(fullPath); err != nil {
            utils.Warn(fmt.Sprintf("Failed to play %s: %v", filename, err))
        }
    }()
}

// WAV header helpers
func writeWavHeader(f *os.File, dataLen uint32) error {
    // See RIFF/WAVE specification
    var (
        chunkID       = []byte{'R', 'I', 'F', 'F'}
        format        = []byte{'W', 'A', 'V', 'E'}
        subchunk1ID   = []byte{'f', 'm', 't', ' '}
        subchunk1Size = uint32(16) // PCM
        audioFormat   = uint16(1)  // PCM
        numChannels   = uint16(channels)
        sampleRateU   = uint32(sampleRate)
        byteRate      = sampleRateU * uint32(numChannels) * uint32(bitsPerSample/8)
        blockAlign    = uint16(numChannels * bitsPerSample / 8)
        bitsPS        = uint16(bitsPerSample)
        subchunk2ID   = []byte{'d', 'a', 't', 'a'}
        subchunk2Size = dataLen
        chunkSize     = uint32(36) + subchunk2Size
    )

    if _, err := f.Seek(0, 0); err != nil {
        return err
    }
    bw := bufio.NewWriter(f)
    // RIFF
    if _, err := bw.Write(chunkID); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, chunkSize); err != nil { return err }
    if _, err := bw.Write(format); err != nil { return err }
    // fmt
    if _, err := bw.Write(subchunk1ID); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, subchunk1Size); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, audioFormat); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, numChannels); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, sampleRateU); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, byteRate); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, blockAlign); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, bitsPS); err != nil { return err }
    // data
    if _, err := bw.Write(subchunk2ID); err != nil { return err }
    if err := binary.Write(bw, binary.LittleEndian, subchunk2Size); err != nil { return err }

    if err := bw.Flush(); err != nil { return err }
    // seek to the start of data
    _, err := f.Seek(wavHeaderLen, 0)
    return err
}

// NewVoiceRunner creates a new voice runner with configuration and callbacks
func NewVoiceRunner(config types.VoiceConfig, callbacks types.VoiceCallbacks) *VoiceRunner {
    return &VoiceRunner{
        config:    config,
        callbacks: callbacks,
        stopChan:  make(chan bool, 1),
    }
}

// Start starts the voice recognition
func (vr *VoiceRunner) Start() error {
    vr.mutex.Lock()
    defer vr.mutex.Unlock()
    
    if vr.running {
        return errors.New("voice recognition already running")
    }
    
    vr.running = true
    go vr.run()
    return nil
}

// Stop stops the voice recognition
func (vr *VoiceRunner) Stop() error {
    vr.mutex.Lock()
    defer vr.mutex.Unlock()
    
    if !vr.running {
        return nil
    }
    
    vr.running = false
    select {
    case vr.stopChan <- true:
    default:
    }
    
    return nil
}

// IsRunning returns whether voice recognition is currently running
func (vr *VoiceRunner) IsRunning() bool {
    vr.mutex.RLock()
    defer vr.mutex.RUnlock()
    return vr.running
}

func (vr *VoiceRunner) getActiveSession() *OpenAISession {
    vr.sessionMutex.RLock()
    defer vr.sessionMutex.RUnlock()
    return vr.activeSession
}

func (vr *VoiceRunner) setActiveSession(s *OpenAISession) {
    vr.sessionMutex.Lock()
    defer vr.sessionMutex.Unlock()
    vr.activeSession = s
}

// startOpenAISession runs a single OpenAI Realtime conversation.
// Called as a goroutine when a wake word is detected and OPENAI_KEY is set.
func (vr *VoiceRunner) startOpenAISession(apiKey string, restartPython func(), resetFile func()) {
    // Don't start a second session if one is already active.
    if vr.getActiveSession() != nil {
        return
    }

    intents, err := loadIntentsData()
    if err != nil {
        utils.Warn(fmt.Sprintf("OpenAI session: load intents: %v", err))
        return
    }

    cfg := config.GetConfig()
    session := NewOpenAISession(apiKey, intents.Devices, SessionContext{
        Room:      cfg.Voice.Room,
        Languages: cfg.Voice.Languages,
    }, cfg.Voice.EchoCancellation)

    // Wire callbacks through the existing VoiceRunner callback chain.
    session.OnCommand = func(cmd types.DeviceCommand) {
        result := &types.IntentResult{
            Success:  true,
            Input:    cmd.CustomName + " " + cmd.Property,
            Commands: []types.DeviceCommand{cmd},
        }
        if vr.callbacks.OnIntent != nil {
            vr.callbacks.OnIntent(result.Input, result)
        }
    }
    session.OnTranscript = func(text string) {
        if vr.callbacks.OnTranscription != nil {
            vr.callbacks.OnTranscription(text, 0, 0)
        }
    }
    session.OnError = func(e error) {
        if vr.callbacks.OnError != nil {
            vr.callbacks.OnError(e.Error(), 0)
        }
    }
    session.OnEnd = func() {
        PlayAudioFile("done-arnav-geddada.wav")
    }

    if err := session.Connect(); err != nil {
        utils.Warn(fmt.Sprintf("OpenAI session: connect failed: %v", err))
        if vr.callbacks.OnError != nil {
            vr.callbacks.OnError(fmt.Sprintf("OpenAI connect: %v", err), 0)
        }
        return
    }
    defer session.Close()

    // Redirect mic audio to OpenAI instead of the WAV file.
    vr.setActiveSession(session)
    defer vr.setActiveSession(nil)

    // Drop the audio recorded before the session so the listener doesn't re-read it (and re-detect
    // the same wake word) when it restarts; mic audio goes to OpenAI until the session ends.
    resetFile()

    // Start 24 kHz playback for the AI's spoken responses.
    go startOpenAIPlayback(session.audioOut, session.Done(), session.echoCanceller)

    // Block until the session ends.
    <-session.Done()

    // Resume wake word detection.
    resetFile()
    utils.Log("OpenAI Realtime session ended, resuming wake word detection")
}

// run is the main voice recognition loop (refactored from original Run function)
func (vr *VoiceRunner) run() {
    defer func() {
        vr.mutex.Lock()
        vr.running = false
        vr.mutex.Unlock()
        
        // Recover from any panic to prevent crashing
        if r := recover(); r != nil {
            utils.Warn(fmt.Sprintf("Voice recognition panicked: %v", r))
        }
    }()

    openAIKey := os.Getenv("OPENAI_KEY")
    useOpenAI := openAIKey != ""

    utils.Log("OpenWake Voice Assistant starting")
    if useOpenAI {
        utils.Log("OpenAI Realtime mode enabled (OPENAI_KEY set)")
    }
    utils.Debug(fmt.Sprintf("Whisper Model: %s", vr.config.WhisperModel))
    utils.Debug(fmt.Sprintf("Whisper Device: %s", vr.config.WhisperDevice))
    utils.Debug(fmt.Sprintf("Compute Type: %s", vr.config.ComputeType))
    utils.Debug(fmt.Sprintf("Wake Threshold: %.2f", vr.config.WakeThreshold))

    // Log the executable directory for debugging
    if execDir, err := getExecutableDir(); err == nil {
        utils.Debug(fmt.Sprintf("Executable Dir: %s", execDir))
        utils.Debug(fmt.Sprintf("Assets Dir: %s", filepath.Join(execDir, "assets", "voice")))
    }

    // List available audio input devices
    if err := ListAudioInputDevices(); err != nil {
        utils.Warn(fmt.Sprintf("Failed to enumerate audio devices: %v", err))
    }

    // Prepare audio file (relative to executable)
    outPath := buildPath("audio.wav")
    f, err := os.Create(outPath)
    if err != nil {
        utils.Warn(fmt.Sprintf("Failed to create audio file: %v", err))
        utils.Warn("Voice recognition disabled - cannot create audio file")
        if vr.callbacks.OnError != nil {
            vr.callbacks.OnError(fmt.Sprintf("Failed to create audio file: %v", err), 0.0)
        }
        return
    }
    defer f.Close()

    // Placeholder header (dataLen = 0); we update on exit
    if err := writeWavHeader(f, 0); err != nil {
        utils.Warn(fmt.Sprintf("Failed to write WAV header: %v", err))
        utils.Warn("Voice recognition disabled - cannot write audio header")
        if vr.callbacks.OnError != nil {
            vr.callbacks.OnError(fmt.Sprintf("Failed to write WAV header: %v", err), 0.0)
        }
        return
    }

    var py *exec.Cmd
    var pyStdin *os.File

    var totalBytes uint64
    var fileMutex sync.RWMutex

    processIntent := func(transcription string) *types.IntentResult {
        utils.Debug(fmt.Sprintf("Processing intent for: \"%s\"", transcription))

        // Use Python script from assets/voice directory
        intentScript := buildAssetPath("intent.py")
        cmd := exec.Command("python3", intentScript, transcription)
        output, err := cmd.Output()
        if err != nil {
            utils.Warn(fmt.Sprintf("Intent processing failed: %v", err))
            return nil
        }

        var result types.IntentResult
        if err := utils.ParseScriptOutput(output, &result); err != nil {
            utils.Warn(fmt.Sprintf("Failed to parse intent result: %v", err))
            utils.Debug(fmt.Sprintf("Raw intent.py output: %q", string(output)))
            utils.Debug(fmt.Sprintf("Output length: %d bytes", len(output)))
            return nil
        }

        return &result
    }

    restartPythonReader := func() {
        if py == nil || pyStdin == nil {
            utils.Debug("Python not running, cannot restart reader")
            return
        }
        _, err := pyStdin.WriteString("RESTART\n")
        if err != nil {
            utils.Warn(fmt.Sprintf("Failed to send restart signal: %v", err))
        }
        if err := pyStdin.Sync(); err != nil {
        }
    }

    resetFile := func() {
        fileMutex.Lock()
        defer fileMutex.Unlock()

        _ = f.Close()

        f, err = os.Create(outPath)
        if err != nil {
            utils.Warn(fmt.Sprintf("reset file error: %v", err))
            return
        }
        if err := writeWavHeader(f, 0); err != nil {
            utils.Warn(fmt.Sprintf("reset header error: %v", err))
            return
        }
        totalBytes = 0
        restartPythonReader()
    }

    startPython := func() {
        if py != nil {
            return // Python already running
        }
        
        // Use Python script from assets/voice directory
        wakeListenerScript := buildAssetPath("wake_listener.py")
        pythonBin := "python3"
        if p := os.Getenv("PYTHON_BIN"); p != "" {
            pythonBin = p
        }
        // Save a clip of the audio leading up to every wake trigger, for debugging false positives
        triggerDir := config.GetDataPath("wake-triggers")
        if abs, err := filepath.Abs(triggerDir); err == nil {
            triggerDir = abs
        }
        py = exec.Command(pythonBin, "-u", wakeListenerScript,
            "--file", outPath,
            "--whisper-model", vr.config.WhisperModel,
            "--whisper-device", vr.config.WhisperDevice,
            "--compute-type", vr.config.ComputeType,
            "--trigger-dir", triggerDir)
        if useOpenAI {
            // OpenAI Realtime handles the conversation; local Whisper would only burn CPU on the odroid
            py.Args = append(py.Args, "--wake-only")
        }
        py.Stderr = os.Stderr

        if os.Getenv("DEBUG_PYTHON") != "" {
            utils.Debug(fmt.Sprintf("Starting Python listener with args: %v", py.Args))
        }

        // Create pipes for stdin and stdout
        stdin, err := py.StdinPipe()
        if err != nil {
            utils.Warn(fmt.Sprintf("stdin pipe error: %v", err))
            return
        }
        pyStdin = stdin.(*os.File)

        stdout, err := py.StdoutPipe()
        if err != nil {
            utils.Warn(fmt.Sprintf("stdout pipe error: %v", err))
            return
        }

        if err := py.Start(); err != nil {
            utils.Warn(fmt.Sprintf("start python error: %v", err))
            return
        }

        utils.Debug(fmt.Sprintf("Python listener started, pid=%d", py.Process.Pid))
        
        // Monitor Python stdout in a goroutine
        go func() {
            scanner := bufio.NewScanner(stdout)
            for scanner.Scan() {
                line := scanner.Text()
                var event PythonEvent
                if err := json.Unmarshal([]byte(line), &event); err != nil {
                    if os.Getenv("DEBUG_PYTHON") != "" {
                        utils.Debug(fmt.Sprintf("PYTHON: %s", line))
                    }
                    continue
                }

                switch event.Type {
                case "wakeword":
                    utils.Debug(fmt.Sprintf("WAKE WORD DETECTED: %s (score: %.3f)", event.Label, event.Score))
                    if event.Clip != "" {
                        utils.Log(fmt.Sprintf("Wake trigger clip saved: %s", event.Clip))
                    }
                    PlayAudioFile("request-arnav-geddada.wav")
                    if vr.callbacks.OnWakeWordDetected != nil {
                        vr.callbacks.OnWakeWordDetected(event.Label, event.Score)
                    }
                    if useOpenAI {
                        go vr.startOpenAISession(openAIKey, restartPythonReader, resetFile)
                    }
                case "wake_blocked":
                    utils.Log(fmt.Sprintf("Wake word blocked: %s (score: %.3f) %s clip=%s", event.Label, event.Score, event.Message, event.Clip))
                case "listening_start":
                    if event.Message != "" {
                        utils.Debug(event.Message)
                    } else {
                        utils.Debug("Started listening for speech...")
                    }
                case "audio_debug":
                    if os.Getenv("DEBUG_PYTHON") != "" {
                        utils.Debug(fmt.Sprintf("AUDIO DEBUG: %s", event.Message))
                    }
                case "prefilter_debug":
                    utils.Log(fmt.Sprintf("PREFILTER: %s", event.Message))
                case "silence_detected":
                    if vr.getActiveSession() != nil {
                        break // OpenAI handles silence via its own VAD
                    }
                    PlayAudioFile("processing-soundreality.wav")
                    utils.Debug(event.Message)
                case "max_buffer_reached":
                    utils.Debug(event.Message)
                case "transcription":
                    if vr.getActiveSession() != nil {
                        resetFile()
                        break // OpenAI handles transcription
                    }
                    if event.AudioDuration > 0 && event.ProcessingTime > 0 {
                        utils.Log(fmt.Sprintf("TRANSCRIPTION (%.2fs audio, %.3fs processing): \"%s\"",
                            event.AudioDuration, event.ProcessingTime, event.Text))
                    } else {
                        utils.Log(fmt.Sprintf("TRANSCRIPTION: \"%s\"", event.Text))
                    }
                    
                    // Call transcription callback
                    if vr.callbacks.OnTranscription != nil {
                        vr.callbacks.OnTranscription(event.Text, event.AudioDuration, event.ProcessingTime)
                    }
                    
                    if event.Text != "" {
                        intentResult := processIntent(event.Text)
                        if intentResult != nil {
                            if intentResult.Success {
                                utils.Debug(fmt.Sprintf("SUCCESS: Processed %d device commands", len(intentResult.Commands)))
                                for i, cmd := range intentResult.Commands {
                                    utils.Debug(fmt.Sprintf("COMMAND %d: %s (%s) -> %s = %v",
                                        i+1, cmd.CustomName, cmd.IEEEAddress, cmd.Property, cmd.Value))
                                }

                                // Call intent callback
                                if vr.callbacks.OnIntent != nil {
                                    vr.callbacks.OnIntent(event.Text, intentResult)
                                }
                            } else {
                                utils.Warn(fmt.Sprintf("Intent processing failed: %s", intentResult.Error))
                            }
                        }
                    }

                    PlayAudioFile("done-arnav-geddada.wav")

                    utils.Debug("Resetting audio file after transcription...")
                    resetFile()
                case "error":
                    if event.ProcessingTime > 0 {
                        utils.Warn(fmt.Sprintf("Error (%.3fs processing): %s", event.ProcessingTime, event.Message))
                    } else {
                        utils.Warn(fmt.Sprintf("Error: %s", event.Message))
                    }

                    // Call error callback
                    if vr.callbacks.OnError != nil {
                        vr.callbacks.OnError(event.Message, event.ProcessingTime)
                    }
                case "info":
                    utils.Log(event.Message)
                default:
                    utils.Debug(fmt.Sprintf("Unknown event type: %s", event.Type))
                }
            }
            if err := scanner.Err(); err != nil {
                utils.Warn(fmt.Sprintf("Python stdout scanner error: %v", err))
            }
        }()
    }

    startPython()

    resetTimer := time.NewTicker(resetInterval)
    defer resetTimer.Stop()
    go func() {
        for range resetTimer.C {
            resetFile()
        }
    }()

    const maxRetries = 3
    const retryDelay = 3 * time.Second
    // Reopen the mic if it delivers nothing for this long (USB replug / card renumbering leaves
    // miniaudio silently reading from a device that no longer exists)
    const captureStallTimeout = 5 * time.Second

    // The audio context lives for the whole run: playback (PlayWAVFile, OpenAI replies) shares it,
    // so only the capture device is torn down and reopened when the mic goes away.
    var ctx *malgo.AllocatedContext
    time.Sleep(2 * time.Second) // let audio devices settle at startup
    for attempt := 1; ; attempt++ {
        var err error
        ctx, err = malgo.InitContext(nil, malgo.ContextConfig{}, func(message string) {
            utils.Debug(fmt.Sprintf("[malgo] %s", message))
        })
        if err == nil {
            break
        }
        utils.Warn(fmt.Sprintf("Failed to initialize audio context (attempt %d): %v", attempt, err))
        if attempt == maxRetries {
            utils.Warn("Voice recognition disabled - no audio device available")
            if vr.callbacks.OnError != nil {
                vr.callbacks.OnError(fmt.Sprintf("Audio initialization failed: %v", err), 0.0)
            }
            return
        }
        time.Sleep(retryDelay)
    }

    // Store context globally so PlayWAVFile can reuse it
    sharedAudioCtxMutex.Lock()
    sharedAudioCtx = ctx
    sharedAudioCtxMutex.Unlock()
    defer func() {
        sharedAudioCtxMutex.Lock()
        sharedAudioCtx = nil
        sharedAudioCtxMutex.Unlock()
        _ = ctx.Uninit()
        ctx.Free()
    }()

    var lastFrameAt atomic.Int64
    captureStopped := make(chan struct{}, 1)

    onRecvFrames := func(_ []byte, pInputSample []byte, frameCount uint32) {
        if len(pInputSample) == 0 {
            return
        }
        lastFrameAt.Store(time.Now().UnixNano())

        // During an OpenAI session, forward audio there instead of the WAV file.
        if session := vr.getActiveSession(); session != nil && session.IsActive() {
            session.SendAudio(pInputSample)
            return
        }

        fileMutex.RLock()
        defer fileMutex.RUnlock()

        if f == nil {
            return
        }

        if _, writeErr := f.Write(pInputSample); writeErr != nil {
            if !errors.Is(writeErr, os.ErrClosed) {
                utils.Warn(fmt.Sprintf("write error: %v", writeErr))
            }
            return
        }
        totalBytes += uint64(len(pInputSample))
    }

    openCapture := func() (*malgo.Device, string, error) {
        deviceConfig := malgo.DefaultDeviceConfig(malgo.Capture)
        deviceConfig.Capture.Format = malgo.FormatS16
        deviceConfig.Capture.Channels = channels
        deviceConfig.SampleRate = sampleRate
        deviceConfig.Alsa.NoMMap = 1

        deviceName := "default"
        if (vr.config.InputDevice != "default" && vr.config.InputDevice != "") || vr.config.InputDeviceName != "" {
            deviceInfo, findErr := findAudioDevice(ctx, vr.config.InputDevice, vr.config.InputDeviceName, malgo.Capture)
            switch {
            case findErr == nil:
                deviceConfig.Capture.DeviceID = deviceInfo.ID.Pointer()
                deviceName = deviceInfo.Name()
            case vr.config.InputDeviceName != "":
                // The chosen mic is not plugged in: wait for it rather than listening on another device
                return nil, "", findErr
            default:
                utils.Warn(fmt.Sprintf("Failed to find input device '%s', using default: %v", vr.config.InputDevice, findErr))
            }
        }

        dev, err := malgo.InitDevice(ctx.Context, deviceConfig, malgo.DeviceCallbacks{
            Data: onRecvFrames,
            Stop: func() {
                select {
                case captureStopped <- struct{}{}:
                default:
                }
            },
        })
        if err != nil {
            return nil, "", err
        }
        if err := dev.Start(); err != nil {
            dev.Uninit()
            return nil, "", err
        }
        lastFrameAt.Store(time.Now().UnixNano())
        return dev, deviceName, nil
    }

    var device *malgo.Device
    closeCapture := func() {
        if device == nil {
            return
        }
        _ = device.Stop()
        device.Uninit()
        device = nil
        select { // drop the Stop notification our own Stop() just produced
        case <-captureStopped:
        default:
        }
    }

    // Play startup sound before capture starts
    if err := PlayWAVFile(buildAssetPath("processing-soundreality.wav")); err != nil {
        utils.Warn(fmt.Sprintf("Failed to play startup sound: %v", err))
    }

    watchdog := time.NewTicker(time.Second)
    defer watchdog.Stop()
    openFailing := false

captureLoop:
    for {
        if device == nil {
            dev, name, err := openCapture()
            if err != nil {
                if !openFailing {
                    utils.Warn(fmt.Sprintf("Audio capture unavailable, retrying every %v: %v", retryDelay, err))
                    if vr.callbacks.OnError != nil {
                        vr.callbacks.OnError(fmt.Sprintf("Audio capture unavailable: %v", err), 0.0)
                    }
                    openFailing = true
                }
                select {
                case <-vr.stopChan:
                    break captureLoop
                case <-time.After(retryDelay):
                }
                continue
            }
            device, openFailing = dev, false
            utils.Log(fmt.Sprintf("Capturing @ %d Hz, %d ch, %d-bit from %s - Voice recognition active.", sampleRate, channels, bitsPerSample, name))
        }

        select {
        case <-vr.stopChan:
            break captureLoop
        case <-captureStopped:
            utils.Warn("Audio capture stopped unexpectedly (mic disconnected?), reopening")
            closeCapture()
        case <-watchdog.C:
            if stalled := time.Since(time.Unix(0, lastFrameAt.Load())); stalled > captureStallTimeout {
                utils.Warn(fmt.Sprintf("No audio from mic for %v, reopening capture device", stalled.Round(time.Second)))
                closeCapture()
            }
        }
    }

    closeCapture()


    if totalBytes > 0 {
        if err := writeWavHeader(f, uint32(totalBytes)); err != nil {
            utils.Warn(fmt.Sprintf("finalize header: %v", err))
        }
    }

    time.Sleep(300 * time.Millisecond)
    if py != nil {
        if pyStdin != nil {
            _ = pyStdin.Close()
        }
        _ = py.Process.Signal(os.Interrupt)
    }
}
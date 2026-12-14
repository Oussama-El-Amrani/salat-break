//go:build linux

package media

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRealtimeSilence_AutoPausesReplayedVLC(t *testing.T) {
	tmpBin, err := os.MkdirTemp("", "salat-break-rt-mocks-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpBin)

	dbusLogPath := filepath.Join(tmpBin, "dbus.log")

	// Create mock dbus-monitor that simulates VLC emitting PlaybackStatus = "Playing"
	dbusMonitorScript := `#!/bin/bash
echo 'signal time=1700000000 sender=:1.42 -> destination=(null destination) serial=10 path=/org/mpris/MediaPlayer2; interface=org.freedesktop.DBus.Properties; member=PropertiesChanged'
echo '   string "org.mpris.MediaPlayer2.Player"'
echo '   variant       string "Playing"'
sleep 5
`
	err = os.WriteFile(filepath.Join(tmpBin, "dbus-monitor"), []byte(dbusMonitorScript), 0755)
	require.NoError(t, err)

	// Create mock dbus-send reporting VLC as Playing and logging Pause calls
	dbusSendScript := `#!/bin/bash
if [[ "$*" == *"org.freedesktop.DBus.ListNames"* ]]; then
    echo '   string "org.mpris.MediaPlayer2.vlc"'
    exit 0
fi
if [[ "$*" == *"PlaybackStatus"* ]]; then
    echo '   variant       string "Playing"'
    exit 0
fi
if [[ "$*" == *"Metadata"* ]]; then
    echo '   variant       array ['
    echo '      dict entry('
    echo '         string "xesam:title"'
    echo '         variant string "Replay Test.mp3"'
    echo '      )'
    echo '   ]'
    exit 0
fi
if [[ "$*" == *"org.mpris.MediaPlayer2.Player.Pause"* ]]; then
    echo "PAUSED:$*" >> "` + dbusLogPath + `"
    exit 0
fi
exit 0
`
	err = os.WriteFile(filepath.Join(tmpBin, "dbus-send"), []byte(dbusSendScript), 0755)
	require.NoError(t, err)

	prevPath := os.Getenv("PATH")
	os.Setenv("PATH", tmpBin+":"+prevPath)
	defer os.Setenv("PATH", prevPath)

	ctrl := NewController(&noopNotifier{})
	ctrl.StartRealtimeSilence()
	defer ctrl.StopRealtimeSilence()

	require.Eventually(t, func() bool {
		data, err := os.ReadFile(dbusLogPath)
		return err == nil && len(data) > 0
	}, 1*time.Second, 25*time.Millisecond, "VLC should be auto-paused immediately upon Playing signal")

	data, err := os.ReadFile(dbusLogPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "org.mpris.MediaPlayer2.vlc")
}

func TestParsePulseSinkInputsAndFiltering(t *testing.T) {
	sample := `Sink Input #42
	Driver: PipeWire
	Corked: no
	Mute: no
	Properties:
		application.name = "mpv Media Player"
		application.process.binary = "mpv"
		application.process.id = "1234"
		media.name = "Nasheed.mp3"
		media.role = "music"

Sink Input #43
	Driver: PipeWire
	Corked: yes
	Mute: no
	Properties:
		application.name = "ffplay"
		application.process.binary = "ffplay"
		media.name = "stream.ogg"

Sink Input #44
	Driver: PipeWire
	Corked: no
	Mute: no
	Properties:
		application.name = "Zoom"
		application.process.binary = "zoom"
		media.role = "phone"
`
	inputs := parsePulseSinkInputs(sample)
	require.Len(t, inputs, 3)

	assert.Equal(t, "42", inputs[0].ID)
	assert.False(t, inputs[0].Corked)
	assert.False(t, inputs[0].Muted)
	assert.Equal(t, "mpv", inputs[0].providerName())
	assert.Equal(t, "pulse:42:mpv", inputs[0].playerID())
	assert.Equal(t, "Nasheed.mp3", inputs[0].MediaName)
	assert.False(t, isIgnoredPulseStream(inputs[0]))

	assert.Equal(t, "43", inputs[1].ID)
	assert.True(t, inputs[1].Corked)
	assert.Equal(t, "ffplay", inputs[1].providerName())
	assert.False(t, isIgnoredPulseStream(inputs[1]))

	assert.Equal(t, "44", inputs[2].ID)
	assert.True(t, isIgnoredPulseStream(inputs[2]), "phone/zoom stream should be ignored")
}

func TestPauseAndResume_NonMPRISMPVAndDeduplication(t *testing.T) {
	tmpBin, err := os.MkdirTemp("", "salat-break-pulse-mocks-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpBin)

	dbusLogPath := filepath.Join(tmpBin, "dbus.log")
	pactlLogPath := filepath.Join(tmpBin, "pactl.log")

	// Mock dbus-send: only VLC is on MPRIS (mpv is NOT on MPRIS)
	dbusSendScript := `#!/bin/bash
if [[ "$*" == *"org.freedesktop.DBus.ListNames"* ]]; then
    echo '   string "org.mpris.MediaPlayer2.vlc"'
    exit 0
fi
if [[ "$*" == *"PlaybackStatus"* ]]; then
    echo '   variant       string "Playing"'
    exit 0
fi
if [[ "$*" == *"Metadata"* ]]; then
    echo '   variant       array ['
    echo '      dict entry('
    echo '         string "xesam:title"'
    echo '         variant string "VLC Track.mp3"'
    echo '      )'
    echo '   ]'
    exit 0
fi
if [[ "$*" == *"org.mpris.MediaPlayer2.Player.Pause"* ]]; then
    echo "DBUS_PAUSE:$*" >> "` + dbusLogPath + `"
    exit 0
fi
if [[ "$*" == *"org.mpris.MediaPlayer2.Player.Play"* ]]; then
    echo "DBUS_PLAY:$*" >> "` + dbusLogPath + `"
    exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpBin, "dbus-send"), []byte(dbusSendScript), 0755))

	// Mock pactl: reports VLC (duplicate of MPRIS), mpv (non-MPRIS), and Discord (ignored call app)
	pactlScript := `#!/bin/bash
if [[ "$1" == "list" && "$2" == "sink-inputs" ]]; then
cat <<'EOF'
Sink Input #10
	Corked: no
	Mute: no
	Properties:
		application.name = "VLC media player"
		application.process.binary = "vlc"
		media.name = "VLC Track.mp3"

Sink Input #42
	Corked: no
	Mute: no
	Properties:
		application.name = "mpv Media Player"
		application.process.binary = "mpv"
		media.name = "My Song.mp3"

Sink Input #99
	Corked: no
	Mute: no
	Properties:
		application.name = "Discord"
		application.process.binary = "discord"
		media.role = "phone"
EOF
    exit 0
fi
if [[ "$1" == "set-sink-input-mute" ]]; then
    echo "MUTE:$2:$3" >> "` + pactlLogPath + `"
    exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpBin, "pactl"), []byte(pactlScript), 0755))

	prevPath := os.Getenv("PATH")
	os.Setenv("PATH", tmpBin+":"+prevPath)
	defer os.Setenv("PATH", prevPath)

	ctrl := NewController(&noopNotifier{})

	// Verify GetAllPlayers returns MPRIS VLC + Pulse mpv, deduplicates Pulse VLC, and skips Discord
	players := ctrl.GetAllPlayers()
	assert.Contains(t, players, "org.mpris.MediaPlayer2.vlc")
	assert.Contains(t, players, "pulse:42:mpv")
	assert.NotContains(t, players, "pulse:10:vlc")
	assert.NotContains(t, players, "pulse:99:discord")

	// PauseAllPlayers should pause VLC via MPRIS and mute mpv via pactl
	ctrl.PauseAllPlayers()

	dbusLog, err := os.ReadFile(dbusLogPath)
	require.NoError(t, err)
	assert.Contains(t, string(dbusLog), "DBUS_PAUSE:")
	assert.Contains(t, string(dbusLog), "org.mpris.MediaPlayer2.vlc")

	pactlLog, err := os.ReadFile(pactlLogPath)
	require.NoError(t, err)
	assert.Contains(t, string(pactlLog), "MUTE:42:1")
	assert.NotContains(t, string(pactlLog), "MUTE:10:")
	assert.NotContains(t, string(pactlLog), "MUTE:99:")

	// PlayAllPlayers should resume VLC via MPRIS and unmute mpv via pactl
	ctrl.PlayAllPlayers()

	dbusLog, err = os.ReadFile(dbusLogPath)
	require.NoError(t, err)
	assert.Contains(t, string(dbusLog), "DBUS_PLAY:")

	pactlLog, err = os.ReadFile(pactlLogPath)
	require.NoError(t, err)
	assert.Contains(t, string(pactlLog), "MUTE:42:0")

	// Allowlisting mpv should prevent muting mpv during Salat slot
	require.NoError(t, os.Remove(pactlLogPath))
	ctrl.SetAllowedProviders([]string{"mpv"})
	ctrl.PauseAllPlayers()
	_, statErr := os.Stat(pactlLogPath)
	assert.True(t, os.IsNotExist(statErr), "allowed mpv provider should not be muted")
}

func TestRealtimeSilence_AutoSilencesMPVOnPulseEvent(t *testing.T) {
	tmpBin, err := os.MkdirTemp("", "salat-break-rt-pulse-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpBin)

	pactlLogPath := filepath.Join(tmpBin, "pactl.log")

	// Mock dbus-send returning no MPRIS players
	dbusSendScript := `#!/bin/bash
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpBin, "dbus-send"), []byte(dbusSendScript), 0755))

	// Mock pactl supporting both subscribe and list/set-sink-input-mute
	pactlScript := `#!/bin/bash
if [[ "$1" == "subscribe" ]]; then
    echo "Event 'new' on sink-input #77"
    sleep 5
    exit 0
fi
if [[ "$1" == "list" && "$2" == "sink-inputs" ]]; then
cat <<'EOF'
Sink Input #77
	Corked: no
	Mute: no
	Properties:
		application.name = "mpv Media Player"
		application.process.binary = "mpv"
		media.name = "Live Track.mp3"
EOF
    exit 0
fi
if [[ "$1" == "set-sink-input-mute" ]]; then
    echo "MUTE:$2:$3" >> "` + pactlLogPath + `"
    exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpBin, "pactl"), []byte(pactlScript), 0755))

	prevPath := os.Getenv("PATH")
	os.Setenv("PATH", tmpBin+":"+prevPath)
	defer os.Setenv("PATH", prevPath)

	ctrl := NewController(&noopNotifier{})
	ctrl.StartRealtimeSilence()
	defer ctrl.StopRealtimeSilence()

	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pactlLogPath)
		return err == nil && strings.Contains(string(data), "MUTE:77:1")
	}, 1*time.Second, 25*time.Millisecond, "mpv should be auto-silenced immediately upon PulseAudio sink-input event")
}

func TestMPVIPCPauseAndPlay(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "salat-break-mpv-ipc-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	sockPath := filepath.Join(tmpDir, "mpv.sock")
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	defer ln.Close()

	received := make(chan string, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				received <- strings.TrimSpace(line)
				_, _ = c.Write([]byte(`{"error":"success"}` + "\n"))
			}(conn)
		}
	}()

	require.NoError(t, mpvPauseViaIPC(sockPath))
	require.NoError(t, mpvPlayViaIPC(sockPath))

	assert.Equal(t, `{"command":["set_property","pause",true]}`, <-received)
	assert.Equal(t, `{"command":["set_property","pause",false]}`, <-received)
}

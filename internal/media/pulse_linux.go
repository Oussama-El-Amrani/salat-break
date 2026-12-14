//go:build linux

package media

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"
)

const pulsePlayerPrefix = "pulse:"

type pulseSinkInput struct {
	ID        string
	Corked    bool
	Muted     bool
	AppName   string
	Binary    string
	PID       string
	MediaName string
	MediaRole string
}

func (si pulseSinkInput) providerName() string {
	if p := NormalizeProviderName(si.Binary); p != "" {
		return p
	}
	return NormalizeProviderName(si.AppName)
}

func (si pulseSinkInput) playerID() string {
	return fmt.Sprintf("%s%s:%s", pulsePlayerPrefix, si.ID, si.providerName())
}

func parsePulsePlayerID(player string) (sinkID string, provider string, ok bool) {
	if !strings.HasPrefix(player, pulsePlayerPrefix) {
		return "", "", false
	}
	parts := strings.SplitN(player, ":", 3)
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func isIgnoredPulseStream(si pulseSinkInput) bool {
	if si.providerName() == "" {
		return true
	}

	role := strings.ToLower(strings.TrimSpace(si.MediaRole))
	switch role {
	case "phone", "event", "notification", "a11y", "test", "filter", "production":
		return true
	}

	ignoredApps := map[string]bool{
		"zoom":                     true,
		"teams":                    true,
		"teams-for-linux":          true,
		"discord":                  true,
		"vesktop":                  true,
		"slack":                    true,
		"skype":                    true,
		"telegram-desktop":         true,
		"signal-desktop":           true,
		"element-desktop":          true,
		"mumble":                   true,
		"teamspeak":                true,
		"speech-dispatcher":        true,
		"orca":                     true,
		"espeak":                   true,
		"espeak-ng":                true,
		"pipewire":                 true,
		"wireplumber":              true,
		"pulseaudio":               true,
		"gnome-shell":              true,
		"plasmashell":              true,
		"kwin":                     true,
		"canberra-gtk-play":        true,
		"xdg-desktop-portal":       true,
		"xdg-desktop-portal-gtk":   true,
		"xdg-desktop-portal-kde":   true,
		"xdg-desktop-portal-gnome": true,
	}

	if ignoredApps[si.providerName()] {
		return true
	}
	if appNorm := NormalizeProviderName(si.AppName); ignoredApps[appNorm] {
		return true
	}

	return false
}

func parsePulseSinkInputs(output string) []pulseSinkInput {
	var inputs []pulseSinkInput
	var current *pulseSinkInput

	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "Sink Input #") {
			if current != nil {
				inputs = append(inputs, *current)
			}
			id := strings.TrimSpace(strings.TrimPrefix(line, "Sink Input #"))
			current = &pulseSinkInput{ID: id}
			continue
		}
		if current == nil {
			continue
		}

		switch {
		case strings.HasPrefix(line, "Corked:"):
			val := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "Corked:")))
			current.Corked = (val == "yes")
		case strings.HasPrefix(line, "Mute:"):
			val := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "Mute:")))
			current.Muted = (val == "yes")
		case strings.HasPrefix(line, "application.name ="):
			current.AppName = parsePulsePropValue(line)
		case strings.HasPrefix(line, "application.process.binary ="):
			current.Binary = parsePulsePropValue(line)
		case strings.HasPrefix(line, "application.process.id ="):
			current.PID = parsePulsePropValue(line)
		case strings.HasPrefix(line, "media.name ="):
			current.MediaName = parsePulsePropValue(line)
		case strings.HasPrefix(line, "media.role ="):
			current.MediaRole = parsePulsePropValue(line)
		}
	}
	if current != nil {
		inputs = append(inputs, *current)
	}
	return inputs
}

func parsePulsePropValue(line string) string {
	idx := strings.Index(line, "=")
	if idx == -1 {
		return ""
	}
	val := strings.TrimSpace(line[idx+1:])
	return strings.Trim(val, "\"")
}

func getPulseSinkInputs() []pulseSinkInput {
	if _, err := exec.LookPath("pactl"); err != nil {
		return nil
	}
	cmd := exec.Command("pactl", "list", "sink-inputs")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	output, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parsePulseSinkInputs(string(output))
}

func findPulseSinkInputByID(sinkID string) (pulseSinkInput, bool) {
	for _, si := range getPulseSinkInputs() {
		if si.ID == sinkID {
			return si, true
		}
	}
	return pulseSinkInput{}, false
}

func mutePulseSinkInput(sinkID string, mute bool) error {
	flag := "0"
	if mute {
		flag = "1"
	}
	cmd := exec.Command("pactl", "set-sink-input-mute", sinkID, flag)
	return cmd.Run()
}

// findMPVIPCSocket inspects /proc/<pid>/cmdline for an active --input-ipc-server socket.
func findMPVIPCSocket(pid string) string {
	if pid == "" {
		return ""
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%s/cmdline", pid))
	if err != nil {
		return ""
	}
	args := strings.Split(string(data), "\x00")
	var sockPath string
	for i, arg := range args {
		if strings.HasPrefix(arg, "--input-ipc-server=") {
			sockPath = strings.TrimPrefix(arg, "--input-ipc-server=")
			break
		}
		if arg == "--input-ipc-server" && i+1 < len(args) {
			sockPath = args[i+1]
			break
		}
	}
	if sockPath == "" {
		return ""
	}
	if _, err := os.Stat(sockPath); err != nil {
		return ""
	}
	return sockPath
}

func sendMPVIPCCommand(socketPath, payload string) error {
	conn, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := conn.Write([]byte(payload + "\n")); err != nil {
		return err
	}
	buf := make([]byte, 256)
	_, _ = conn.Read(buf)
	return nil
}

func mpvPauseViaIPC(socketPath string) error {
	return sendMPVIPCCommand(socketPath, `{"command":["set_property","pause",true]}`)
}

func mpvPlayViaIPC(socketPath string) error {
	return sendMPVIPCCommand(socketPath, `{"command":["set_property","pause",false]}`)
}

//go:build linux

package media

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
)

func (c *Controller) GetAllPlayers() []string {
	var players []string
	mprisProviders := make(map[string]bool)

	cmd := exec.Command("dbus-send", "--session", "--dest=org.freedesktop.DBus", "--type=method_call", "--print-reply", "/org/freedesktop/DBus", "org.freedesktop.DBus.ListNames")
	output, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("Error listing DBus names: %v", err)
	} else {
		lines := strings.Split(string(output), "\n")
		for _, line := range lines {
			if strings.Contains(line, "org.mpris.MediaPlayer2.") {
				parts := strings.Split(line, "\"")
				if len(parts) >= 2 {
					playerName := parts[1]
					if strings.HasPrefix(playerName, "org.mpris.MediaPlayer2.") {
						players = append(players, playerName)
						if norm := NormalizeProviderName(playerName); norm != "" {
							mprisProviders[norm] = true
						}
					}
				}
			}
		}
	}

	// Universal fallback: discover active PulseAudio / PipeWire audio streams for non-MPRIS players
	// (e.g., mpv Media Player without mpv-mpris, mplayer, ffplay, cmus, mpg123, deadbeef, etc.).
	for _, si := range getPulseSinkInputs() {
		if isIgnoredPulseStream(si) {
			continue
		}
		prov := si.providerName()
		if prov == "" || mprisProviders[prov] {
			continue
		}
		players = append(players, si.playerID())
	}

	return players
}

func extractDBusDictValue(lines []string, keyLineIdx int) string {
	for offset := 1; offset <= 3 && keyLineIdx+offset < len(lines); offset++ {
		valLine := strings.TrimSpace(lines[keyLineIdx+offset])
		if valLine == ")" || strings.HasPrefix(valLine, "dict entry(") {
			break
		}
		parts := strings.Split(valLine, "\"")
		if len(parts) >= 2 {
			return parts[1]
		}
	}
	return ""
}

func (c *Controller) GetMetadata(player string) map[string]string {
	metadata := make(map[string]string)

	if sinkID, prov, ok := parsePulsePlayerID(player); ok {
		metadata["provider"] = prov
		if si, found := findPulseSinkInputByID(sinkID); found {
			if si.MediaName != "" {
				metadata["title"] = si.MediaName
			} else if si.AppName != "" {
				metadata["title"] = si.AppName
			}
			if si.PID != "" {
				metadata["pid"] = si.PID
			}
			if si.AppName != "" {
				metadata["app_name"] = si.AppName
			}
		}
		return metadata
	}

	cmd := exec.Command("dbus-send", "--print-reply", "--session", "--dest="+player, "/org/mpris/MediaPlayer2", "org.freedesktop.DBus.Properties.Get", "string:org.mpris.MediaPlayer2.Player", "string:Metadata")
	output, err := cmd.CombinedOutput()
	if err != nil {
		metadata["provider"] = ResolveProviderName(player, metadata)
		return metadata
	}

	outputStr := string(output)
	lowerOut := strings.ToLower(outputStr)
	if strings.Contains(lowerOut, "spotify") || strings.Contains(lowerOut, "scdn.co") {
		metadata["is_spotify"] = "true"
	}

	lines := strings.Split(outputStr, "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.Contains(line, "string \"xesam:title\""):
			if v := extractDBusDictValue(lines, i); v != "" {
				metadata["title"] = v
			}
		case strings.Contains(line, "string \"xesam:artist\""):
			if v := extractDBusDictValue(lines, i); v != "" {
				metadata["artist"] = v
			}
		case strings.Contains(line, "string \"xesam:album\""):
			if v := extractDBusDictValue(lines, i); v != "" {
				metadata["album"] = v
			}
		case strings.Contains(line, "string \"mpris:artUrl\""):
			if v := extractDBusDictValue(lines, i); v != "" {
				metadata["artUrl"] = v
			}
		case strings.Contains(line, "string \"xesam:url\""):
			if v := extractDBusDictValue(lines, i); v != "" {
				metadata["url"] = v
			}
		}
	}

	metadata["provider"] = ResolveProviderName(player, metadata)
	return metadata
}

func (c *Controller) GetPlaybackStatus(player string) string {
	if sinkID, _, ok := parsePulsePlayerID(player); ok {
		si, found := findPulseSinkInputByID(sinkID)
		if !found {
			return ""
		}
		if si.Corked || si.Muted {
			return "Paused"
		}
		return "Playing"
	}

	cmd := exec.Command("dbus-send", "--print-reply", "--session", "--dest="+player, "/org/mpris/MediaPlayer2", "org.freedesktop.DBus.Properties.Get", "string:org.mpris.MediaPlayer2.Player", "string:PlaybackStatus")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	outStr := string(output)
	if strings.Contains(outStr, "\"Playing\"") {
		return "Playing"
	}
	if strings.Contains(outStr, "\"Paused\"") {
		return "Paused"
	}
	if strings.Contains(outStr, "\"Stopped\"") {
		return "Stopped"
	}
	return ""
}

// StartRealtimeSilence launches background watchers (dbus-monitor for MPRIS and
// pactl subscribe for PulseAudio/PipeWire streams) that immediately pause or silence
// any non-allowed media player the moment it starts or resumes playing during an active Salat slot.
func (c *Controller) StartRealtimeSilence() {
	c.mu.Lock()
	if c.silenceCancel != nil {
		c.mu.Unlock()
		return
	}
	_, hasDBusMonitor := exec.LookPath("dbus-monitor")
	_, hasPactl := exec.LookPath("pactl")
	if hasDBusMonitor != nil && hasPactl != nil {
		c.mu.Unlock()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	c.silenceCancel = cancel
	c.mu.Unlock()

	triggerCh := make(chan struct{}, 1)

	// Worker goroutine: coalesces bursts of DBus/PulseAudio signals and enforces silence immediately
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-triggerCh:
				select {
				case <-ctx.Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
				if ctx.Err() == nil {
					c.EnforceSilence()
				}
			}
		}
	}()

	// MPRIS DBus signal monitor goroutine
	if hasDBusMonitor == nil {
		go func() {
			cmd := exec.CommandContext(
				ctx,
				"dbus-monitor",
				"--session",
				"type='signal',interface='org.freedesktop.DBus.Properties',member='PropertiesChanged',path='/org/mpris/MediaPlayer2'",
				"type='signal',interface='org.freedesktop.DBus',member='NameOwnerChanged',arg0namespace='org.mpris.MediaPlayer2'",
			)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return
			}
			if err := cmd.Start(); err != nil {
				return
			}

			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				line := scanner.Text()
				if strings.Contains(line, "\"Playing\"") || strings.Contains(line, "org.mpris.MediaPlayer2.") {
					select {
					case triggerCh <- struct{}{}:
					default:
					}
				}
			}
			_ = cmd.Wait()
		}()
	}

	// PulseAudio / PipeWire sink-input monitor goroutine (for mpv and other non-MPRIS players)
	if hasPactl == nil {
		go func() {
			cmd := exec.CommandContext(ctx, "pactl", "subscribe")
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return
			}
			if err := cmd.Start(); err != nil {
				return
			}

			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				line := scanner.Text()
				if strings.Contains(line, "on sink-input") &&
					(strings.Contains(line, "'new'") || strings.Contains(line, "'change'")) {
					select {
					case triggerCh <- struct{}{}:
					default:
					}
				}
			}
			_ = cmd.Wait()
		}()
	}
}

// StopRealtimeSilence terminates the background DBus signal watcher when a Salat slot ends.
func (c *Controller) StopRealtimeSilence() {
	c.mu.Lock()
	cancel := c.silenceCancel
	c.silenceCancel = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (c *Controller) PauseAllPlayers() {
	c.pauseAllPlayers(false)
}

func (c *Controller) EnforceSilence() {
	c.pauseAllPlayers(true)
}

func (c *Controller) pauseLinuxPlayer(player string, meta map[string]string) {
	if sinkID, prov, ok := parsePulsePlayerID(player); ok {
		if prov == "mpv" && meta != nil && meta["pid"] != "" {
			if sock := findMPVIPCSocket(meta["pid"]); sock != "" {
				if err := mpvPauseViaIPC(sock); err == nil {
					if c.ipcPaused == nil {
						c.ipcPaused = make(map[string]string)
					}
					c.ipcPaused[player] = sock
					return
				}
			}
		}
		_ = mutePulseSinkInput(sinkID, true)
		return
	}

	cmd := exec.Command("dbus-send", "--session", "--print-reply", "--dest="+player, "/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player.Pause")
	_ = cmd.Run()
}

func (c *Controller) playLinuxPlayer(player string) {
	if sinkID, _, ok := parsePulsePlayerID(player); ok {
		if sock, hadIPC := c.ipcPaused[player]; hadIPC {
			_ = mpvPlayViaIPC(sock)
			delete(c.ipcPaused, player)
			return
		}
		_ = mutePulseSinkInput(sinkID, false)
		return
	}

	cmd := exec.Command("dbus-send", "--session", "--print-reply", "--dest="+player, "/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player.Play")
	_ = cmd.Run()
}

func (c *Controller) pauseAllPlayers(accumulate bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !accumulate {
		c.playersToResume = []string{}
		c.ipcPaused = make(map[string]string)
	}
	players := c.GetAllPlayers()
	if len(players) == 0 {
		return
	}

	var pausedTitles []string
	for _, player := range players {
		// Fast path during active silence enforcement: check PlaybackStatus first to avoid
		// unnecessary metadata queries or repetitive log lines for already-paused players.
		status := c.GetPlaybackStatus(player)
		if accumulate && status != "Playing" {
			continue
		}

		meta := c.GetMetadata(player)
		title := meta["title"]
		artist := meta["artist"]

		if c.IsProviderAllowed(player, meta) {
			if !accumulate {
				log.Printf("Provider %s (%s) is allowed during Salat slot. Skipping pause.", ResolveProviderName(player, meta), player)
			}
			continue
		}

		if c.IsMusic(player, meta) {
			if status == "Playing" {
				log.Printf("Pausing media provider %s: %s - %s", player, artist, title)
				c.pauseLinuxPlayer(player, meta)

				if title != "" {
					pausedTitles = append(pausedTitles, title)
				} else {
					pausedTitles = append(pausedTitles, ResolveProviderName(player, meta))
				}

				// Only add to playersToResume if not already present
				found := false
				for _, p := range c.playersToResume {
					if p == player {
						found = true
						break
					}
				}
				if !found {
					c.playersToResume = append(c.playersToResume, player)
				}
			} else if !accumulate {
				log.Printf("Media provider %s is not playing (status: %s). Ignored.", player, status)
			}
		} else if !accumulate && title != "" {
			log.Printf("Non-music browser media detected on %s: %s. Not pausing.", player, title)
		}
	}

	if len(pausedTitles) > 0 {
		msg := fmt.Sprintf("Paused: %s", strings.Join(pausedTitles, ", "))
		if len(pausedTitles) > 2 {
			msg = fmt.Sprintf("Paused %d media players", len(pausedTitles))
		}
		if accumulate {
			c.notifier.SendNotification("Media Paused during prayer window", msg)
		} else {
			c.notifier.SendNotification("Media Paused", msg)
		}
	}
}

func (c *Controller) PlayAllPlayers() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.playersToResume) == 0 {
		return
	}
	for _, player := range c.playersToResume {
		log.Printf("Resuming %s...", player)
		c.playLinuxPlayer(player)
	}
	c.playersToResume = []string{}
}

func (c *Controller) ForcePlayAllPlayers() {
	c.mu.Lock()
	defer c.mu.Unlock()

	players := c.GetAllPlayers()
	for _, p := range players {
		log.Printf("Test: Resuming player %s", p)
		c.playLinuxPlayer(p)
	}
}

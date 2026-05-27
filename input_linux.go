//go:build linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// scaleX/scaleY: window size (or fallback display size) / TV coordinate space (1920×1080).
// offsetX/offsetY: window position (origin offset), 0 when window is at (0,0).
// Updated every 500ms via updateWindowScale.
var scaleX atomic.Value // float64
var scaleY atomic.Value // float64
var offsetX atomic.Value // float64
var offsetY atomic.Value // float64

func init() {
	scaleX.Store(1.0)
	scaleY.Store(1.0)
	offsetX.Store(0.0)
	offsetY.Store(0.0)
}

// cmdCh carries all xdotool commands (keys, clicks).
// moveCh carries mouse moves — buffered 1, drops stale coords.
// xdoSwitchCh signals the worker to restart on a new display.
var moveCh = make(chan [2]int, 1)
var cmdCh = make(chan string, 64)
var xdoSwitchCh = make(chan [2]string, 1)

// inputInit starts the persistent xdotool worker goroutine and a
// periodic goroutine that refreshes scale and switches display when
// the active game display changes (e.g. game launched / exited).
func inputInit() {
	initXdoWorker()
	go func() {
		var lastDisp string
		for {
			time.Sleep(500 * time.Millisecond)
			disp, xauth := activeDisplay()
			updateWindowScale(disp, xauth)
			if disp == lastDisp {
				continue
			}
			lastDisp = disp
			select {
			case xdoSwitchCh <- [2]string{disp, xauth}:
			default:
			}
		}
	}()
}

// inputMove scales TV coords to actual screen size and sends to xdotool.
func inputMove(x, y int) {
	sx := scaleX.Load().(float64)
	sy := scaleY.Load().(float64)
	ox := offsetX.Load().(float64)
	oy := offsetY.Load().(float64)
	fx := int(math.Round(float64(x)*sx + ox))
	fy := int(math.Round(float64(y)*sy + oy))
	if fx == 0 && fy == 0 {
		return
	}
	select {
	case moveCh <- [2]int{fx, fy}:
	default:
		select {
		case <-moveCh:
		default:
		}
		moveCh <- [2]int{fx, fy}
	}
}

// inputKey sends a key down or up event via xdotool.
func inputKey(key string, down bool) {
	if down {
		ydoCmd("keydown", key)
	} else {
		ydoCmd("keyup", key)
	}
}

// inputClick sends a mouse button down or up event via xdotool.
func inputClick(button string, down bool) {
	var btn string
	switch button {
	case "left":
		btn = "1"
	case "right":
		btn = "3"
	case "x1":
		btn = "8"
	case "x2":
		btn = "9"
	default:
		return
	}
	if down {
		ydoCmd("mousedown", btn)
	} else {
		ydoCmd("mouseup", btn)
	}
}

// inputScroll sends a scroll event via xdotool.
func inputScroll(delta int) {
	if delta > 0 {
		ydoCmd("click", "4")
	} else {
		ydoCmd("click", "5")
	}
}

// inputBackKey: Esc in gamescope (Steam Big Picture), x1 mouse button in KDE.
func inputBackKey(pressed bool) {
	if isGamescopeSession() {
		inputKey("Escape", pressed)
	} else {
		inputClick("x1", pressed)
	}
}

// inputRedKey: Ctrl+1 (Steam menu) in gamescope, Super in KDE.
func inputRedKey(pressed bool) {
	if pressed {
		if isGamescopeSession() {
			go sendSteamMenu()
		} else {
			inputKey("super", true)
		}
	} else {
		if !isGamescopeSession() {
			inputKey("super", false)
		}
	}
}

// inputYellowKey: Ctrl+2 (Steam QAM) in gamescope, middle click in KDE.
func inputYellowKey(pressed bool) {
	if pressed {
		if isGamescopeSession() {
			go func() {
				cmd := exec.Command("/usr/bin/ydotool", "key", "29:1", "3:1", "3:0", "29:0")
				cmd.Env = append(os.Environ(), "YDOTOOL_SOCKET=/run/user/1000/.ydotool_socket")
				if err := cmd.Run(); err != nil {
					log.Printf("sendQAM: %v", err)
				}
			}()
		} else {
			ydoCmd("mousedown 2")
		}
	} else {
		if !isGamescopeSession() {
			ydoCmd("mouseup 2")
		}
	}
}

// --- xdotool internals ---

func ydoCmd(args ...string) {
	cmdCh <- strings.Join(args, " ")
}

// isGamescopeSession returns true when kwin_wayland is not running (i.e. we're in gamescope).
func isGamescopeSession() bool {
	matches, _ := filepath.Glob("/proc/*/cmdline")
	for _, f := range matches {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if bytes.Contains(data, []byte("kwin_wayland")) {
			return false
		}
	}
	return true
}

// sendSteamMenu sends Ctrl+1 via ydotool — opens/closes Steam menu in gamescope.
func sendSteamMenu() {
	cmd := exec.Command("/usr/bin/ydotool", "key", "29:1", "2:1", "2:0", "29:0")
	cmd.Env = append(os.Environ(), "YDOTOOL_SOCKET=/run/user/1000/.ydotool_socket")
	if err := cmd.Run(); err != nil {
		log.Printf("sendSteamMenu: %v", err)
	}
}

// activeDisplay returns the best X display for mouse injection and its xauth.
// In KDE: returns the kwin_wayland Xwayland display (found via argv[0]).
// In gamescope: returns :1 (game Xwayland) — no kwin_wayland running.
// Uses isGamescopeSession() instead of relying on getXDisplay returning empty,
// because getXDisplay falls back to /tmp/.X11-unix sockets and may return :0
// even when we're in a gamescope session.
func activeDisplay() (disp, xauth string) {
	disp, xauth = getXDisplay()
	if disp != "" && !isGamescopeSession() {
		return disp, xauth // KDE — kwin_wayland found
	}
	// Gamescope session or fallback display: use :1 (game Xwayland).
	// :0 is Steam BP (Xwayland), :1 is game Xwayland where mouse moves.
	log.Print("gamescope session: using :1 (game Xwayland)")
	return ":1", xauth
}

// focusedWindowName returns the focused window name on disp, or "" on failure.
func focusedWindowName(disp, xauth string) string {
	cmd := exec.Command(
		"/usr/bin/xdotool", "getwindowfocus", "getwindowname",
	)
	cmd.Env = append(os.Environ(), "DISPLAY="+disp, "XAUTHORITY="+xauth)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// withDisplay returns env with DISPLAY and XAUTHORITY set, replacing any
// existing values. C getenv() returns the first match, so we must not
// append when the process env already has DISPLAY.
func withDisplay(disp, xauth string) []string {
	base := os.Environ()
	result := make([]string, 0, len(base)+2)
	for _, kv := range base {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if key == "DISPLAY" || key == "XAUTHORITY" {
			continue
		}
		result = append(result, kv)
	}
	result = append(result, "DISPLAY="+disp)
	if xauth != "" {
		result = append(result, "XAUTHORITY="+xauth)
	}
	return result
}

// getXDisplay returns the active Xwayland display and xauth path by inspecting /proc.
// Checks argv[0] for kwin_wayland (process name, not grep/tool matches).
// Falls back to first /tmp/.X11-unix socket.
func getXDisplay() (display string, xauth string) {
	matches, _ := filepath.Glob("/proc/*/cmdline")
	for _, f := range matches {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		args := bytes.Split(data, []byte{0})
		if len(args) == 0 {
			continue
		}
		// Check argv[0] only — must end with "kwin_wayland" to avoid matching
		// grep/tool arguments that contain the string.
		argv0 := string(args[0])
		if !strings.HasSuffix(argv0, "kwin_wayland") {
			continue
		}
		for i, a := range args {
			switch string(a) {
			case "--xwayland-display":
				if i+1 < len(args) {
					display = string(args[i+1])
				}
			case "--xwayland-xauthority":
				if i+1 < len(args) {
					xauth = string(args[i+1])
				}
			}
		}
		if display != "" {
			return display, xauth
		}
	}

	// Fallback: first X socket
	sockets, _ := filepath.Glob("/tmp/.X11-unix/X*")
	if len(sockets) > 0 {
		num := strings.TrimPrefix(filepath.Base(sockets[0]), "X")
		display = ":" + num
	}

	// Fallback xauth
	for _, f := range matches {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		args := bytes.Split(data, []byte{0})
		for i, a := range args {
			if string(a) == "--xwayland-xauthority" && i+1 < len(args) {
				xauth = string(args[i+1])
				return display, xauth
			}
		}
	}
	return display, xauth
}

// --- Window-aware coordinate scaling ---

// windowGeometry holds position and size of the active window.
type windowGeometry struct {
	x, y, w, h int
}

// getWindowGeometry finds the visible, non-trivial window on the display and
// returns its position and size. Uses xdotool search --onlyvisible to enumerate
// windows, skipping steamcompmgr, Default IME, and tiny 1×1 artifacts.
// This works in gamescope where getactivewindow fails but windows exist.
func getWindowGeometry(disp, xauth string) (windowGeometry, bool) {
	// List all visible windows
	cmd := exec.Command("/usr/bin/xdotool", "search", "--onlyvisible", ".")
	cmd.Env = withDisplay(disp, xauth)
	out, err := cmd.Output()
	if err != nil {
		return windowGeometry{}, false
	}
	ids := strings.Fields(strings.TrimSpace(string(out)))
	for _, idStr := range ids {
		id, err := strconv.Atoi(idStr)
		if err != nil {
			continue
		}
		// Get window name — skip known overlay/IME windows
		nameCmd := exec.Command("/usr/bin/xdotool", "getwindowname", fmt.Sprintf("%d", id))
		nameCmd.Env = withDisplay(disp, xauth)
		nameOut, _ := nameCmd.Output()
		name := strings.TrimSpace(string(nameOut))
		if name == "steamcompmgr" || name == "Default IME" {
			continue
		}

		// Get window geometry
		geo := exec.Command("/usr/bin/xdotool", "getwindowgeometry", fmt.Sprintf("%d", id))
		geo.Env = withDisplay(disp, xauth)
		geoOut, err := geo.Output()
		if err != nil {
			continue
		}
		var g windowGeometry
		for _, line := range strings.Split(strings.TrimSpace(string(geoOut)), "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "Position:"):
				p := strings.TrimPrefix(line, "Position:")
				p = strings.Split(p, "(")[0]
				p = strings.TrimSpace(p)
				parts := strings.Split(p, ",")
				if len(parts) == 2 {
					g.x, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
					g.y, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
				}
			case strings.HasPrefix(line, "Geometry:"):
				geoStr := strings.TrimPrefix(line, "Geometry:")
				geoStr = strings.TrimSpace(geoStr)
				parts := strings.Split(geoStr, "x")
				if len(parts) == 2 {
					gw, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
					gh, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
					g.w = gw
					g.h = gh
				}
			}
		}
		// Skip tiny/artifact windows (steamcompmgr, IME popups)
		if g.w <= 5 || g.h <= 5 {
			continue
		}
		if g.w > 0 && g.h > 0 {
			log.Printf("active window: id=%d name=[%s] pos=%d,%d size=%dx%d",
				id, name, g.x, g.y, g.w, g.h)
			return g, true
		}
	}
	return windowGeometry{}, false
}

// getDisplaySize queries actual screen dimensions via xdotool getdisplaygeometry.
// Returns 0, 0 on failure so the caller can decide whether to keep the previous scale.
func getDisplaySize(disp, xauth string) (w, h int) {
	cmd := exec.Command("/usr/bin/xdotool", "getdisplaygeometry")
	cmd.Env = withDisplay(disp, xauth)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0
	}
	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) != 2 {
		return 0, 0
	}
	w, _ = strconv.Atoi(parts[0])
	h, _ = strconv.Atoi(parts[1])
	return w, h
}

// updateWindowScale computes the letterbox coordinate space for the active
// window in gamescope. Gamescope renders the window at its native size (w×h)
// but letterboxes it into a 16:9 viewport. The actual mouse coordinate space
// is the letterbox viewport, not the display size.
//
//   letterbox_w = w  (window width stays)
//   letterbox_h = w * 9/16  (height scaled to 16:9)
//   offset_x = window.x
//   offset_y = window.y + (letterbox_h - h) / 2
//
// Fallback: if no suitable window found or the window fills the display,
// use display-level scale (like a full-screen game).
func updateWindowScale(disp, xauth string) bool {
	g, ok := getWindowGeometry(disp, xauth)
	if !ok {
		return updateScale(disp, xauth)
	}

	// Check if this is gamescope — only applies letterbox logic in gamescope
	// where the compositor may letterbox windows. On KDE, use display scale.
	if !isGamescopeSession() {
		return updateScale(disp, xauth)
	}

	// Compute letterbox viewport.
	// For a window w×h in a 16:9 viewport:
	//   If w/h > 16/9: window is wider than viewport — letterbox on sides
	//   If w/h < 16/9: window is taller than viewport — letterbox on top/bottom
	w := float64(g.w)
	h := float64(g.h)
	aspectWindow := w / h
	aspectTarget := tvWidth / tvHeight // 1920/1080 = 16:9

	var lbW, lbH float64 // letterbox viewport dimensions
	var offX, offY float64

	if aspectWindow >= aspectTarget {
		// Window is wider than or equal to 16:9 — height is the constraint
		lbW = w
		lbH = w / aspectTarget
		// Letterbox on top and bottom
		offY = (lbH - h) / 2.0
		offX = 0
	} else {
		// Window is taller than 16:9 — width is the constraint
		lbH = h
		lbW = h * aspectTarget
		// Letterbox on left and right
		offX = (lbW - w) / 2.0
		offY = 0
	}

	sx := lbW / tvWidth
	sy := lbH / tvHeight
	ox := float64(g.x) + offX
	oy := float64(g.y) + offY

	oldSx := scaleX.Load().(float64)
	oldSy := scaleY.Load().(float64)
	oldOx := offsetX.Load().(float64)
	oldOy := offsetY.Load().(float64)

	scaleX.Store(sx)
	scaleY.Store(sy)
	offsetX.Store(ox)
	offsetY.Store(oy)

	if sx != oldSx || sy != oldSy || ox != oldOx || oy != oldOy {
		log.Printf("letterbox: win=%dx%d lb=%.0fx%.0f off=%.1f,%.1f → scale=%.4f×%.4f offset=%.1f,%.1f",
			g.w, g.h, lbW, lbH, offX, offY, sx, sy, ox, oy)
	}
	return true
}

// updateScale reads current display size and updates scaleX/scaleY.
// Resets offset to 0 (display-level coordinate space).
func updateScale(disp, xauth string) bool {
	w, h := getDisplaySize(disp, xauth)
	if w == 0 || h == 0 {
		return false
	}
	sx := float64(w) / tvWidth
	sy := float64(h) / tvHeight
	oldSx := scaleX.Load().(float64)
	oldSy := scaleY.Load().(float64)
	scaleX.Store(sx)
	scaleY.Store(sy)
	offsetX.Store(0.0)
	offsetY.Store(0.0)
	if sx != oldSx || sy != oldSy {
		log.Printf("scale: %dx%d → %.4f×%.4f (was %.4f×%.4f)",
			w, h, sx, sy, oldSx, oldSy)
	}
	return true
}

func initXdoWorker() {
	go func() {
		var (
			mu    sync.Mutex
			stdin io.WriteCloser
			cmd   *exec.Cmd
		)

		startXdotool := func(disp, xauth string) {
			mu.Lock()
			defer mu.Unlock()
			if stdin != nil {
				stdin.Close()
				stdin = nil
			}
			if cmd != nil {
				cmd.Wait()
				cmd = nil
			}
			c := exec.Command("/usr/bin/xdotool", "-")
			c.Env = withDisplay(disp, xauth)
			s, err := c.StdinPipe()
			if err != nil {
				log.Printf("xdotool StdinPipe: %v", err)
				return
			}
			if err := c.Start(); err != nil {
				log.Printf("xdotool Start: %v", err)
				return
			}
			cmd = c
			stdin = s
			log.Printf("xdotool started on %s", disp)
			go updateWindowScale(disp, xauth)
		}

		write := func(line string) {
			for attempts := 0; attempts < 3; attempts++ {
				mu.Lock()
				s := stdin
				mu.Unlock()
				if s == nil {
					time.Sleep(time.Duration(500+attempts*500) * time.Millisecond)
					disp, xauth := activeDisplay()
					startXdotool(disp, xauth)
					continue
				}
				if _, err := fmt.Fprintf(s, "%s\n", line); err == nil {
					return
				}
				log.Printf("xdotool write error, retrying in 1s...")
				mu.Lock()
				if stdin != nil {
					stdin.Close()
					stdin = nil
				}
				if cmd != nil {
					cmd.Wait()
					cmd = nil
				}
				mu.Unlock()
				time.Sleep(time.Second)
			}
		}

		// Initial start
		disp, xauth := activeDisplay()
		startXdotool(disp, xauth)

		for {
			select {
			case pos := <-moveCh:
				write(fmt.Sprintf("mousemove %d %d", pos[0], pos[1]))
			case line := <-cmdCh:
				write(line)
			case sw := <-xdoSwitchCh:
				startXdotool(sw[0], sw[1])
			}
		}
	}()
}

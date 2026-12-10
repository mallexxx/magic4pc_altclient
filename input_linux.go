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
var scaleX atomic.Value  // float64
var scaleY atomic.Value  // float64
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
						time.Sleep(3 * time.Second)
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
	// Clamp to zero — xdotool can't handle negative coordinates.
	if fx < 0 {
		fx = 0
	}
	if fy < 0 {
		fy = 0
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
// In gamescope: returns :1 (game Xwayland) if there are visible game windows
// (non-steamcompmgr), otherwise :0 (Steam BP). This handles the case where
// steamcompmgr is always visible on :1 as a compositor surface but the actual
// game/Steam UI is on :0.
func activeDisplay() (disp, xauth string) {
	disp, xauth = getXDisplay()
	if disp != "" && !isGamescopeSession() {
		return disp, xauth // KDE — kwin_wayland found
	}
	// Gamescope session — check if :1 has any visible game windows.
	// If the only visible window is steamcompmgr (2040x1080), use :0 (Steam BP).
	cmd := exec.Command("/usr/bin/xdotool", "search", "--onlyvisible", ".")
	cmd.Env = append(os.Environ(), "DISPLAY=:1")
	out, _ := cmd.Output()
	ids := strings.Fields(strings.TrimSpace(string(out)))
	hasGameWin := false
	for _, idStr := range ids {
		id, err := strconv.Atoi(idStr)
		if err != nil {
			continue
		}
		nameCmd := exec.Command("/usr/bin/xdotool", "getwindowname", fmt.Sprintf("%d", id))
		nameCmd.Env = append(os.Environ(), "DISPLAY=:1")
		nameOut, _ := nameCmd.Output()
		name := strings.TrimSpace(string(nameOut))
		if name == "steamcompmgr" || name == "Default IME" || name == "" {
			continue
		}
		hasGameWin = true
		break
	}
	if hasGameWin {
		log.Print("gamescope: using :1 (game Xwayland)")
		return ":1", xauth
	}
	log.Print("gamescope: using :0 (Steam BP)")
	return ":0", xauth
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

// minimumWindowSize — windows smaller than this (in either dimension) are
// treated as popup menus / tooltips and ignored for letterbox scaling.
// 280px ensures alerts like 288×89 are included, but dropdown menus (208×160) are not.
const minimumWindowSize = 280

// windowGeometry holds position and size of the active window.
type windowGeometry struct {
	x, y, w, h int
}

// getWindowGeometry finds the active (foreground) window on the display.
// In gamescope, _NET_ACTIVE_WINDOW is unavailable, so we first try to find
// the window under the mouse cursor via getmouselocation. If that fails or
// returns the root window or a tiny window, we pick the newest suitable window.
func getWindowGeometry(disp, xauth string) (windowGeometry, bool) {
	// Strategy 1: window under mouse cursor
	mouseCmd := exec.Command("/usr/bin/xdotool", "getmouselocation")
	mouseCmd.Env = withDisplay(disp, xauth)
	mouseOut, err := mouseCmd.Output()
	if err == nil {
		for _, field := range strings.Fields(string(mouseOut)) {
			if strings.HasPrefix(field, "window:") {
				winID := strings.TrimPrefix(field, "window:")
				if id, err := strconv.Atoi(winID); err == nil && id > 0 && id != rootWindowID(disp, xauth) {
					if g, ok := queryWindow(disp, xauth, id); ok && g.w >= minimumWindowSize && g.h >= minimumWindowSize {
						log.Printf("active window (cursor): id=%d size=%dx%d", id, g.w, g.h)
						return g, true
					}
				}
			}
		}
	}

	// Strategy 2: list all visible windows, pick the one with largest ID (most recent).
	// Drop windows that are entirely inside another window's bounding box (popup menus).
	cmd := exec.Command("/usr/bin/xdotool", "search", "--onlyvisible", ".")
	cmd.Env = withDisplay(disp, xauth)
	out, err := cmd.Output()
	if err != nil {
		return windowGeometry{}, false
	}
	ids := strings.Fields(strings.TrimSpace(string(out)))

	type winInfo struct {
		id   int
		g    windowGeometry
		name string
	}
	var wins []winInfo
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
		g, ok := queryWindow(disp, xauth, id)
		if !ok || g.w <= 5 || g.h <= 5 {
			continue
		}
		wins = append(wins, winInfo{id, g, name})
	}

	// Filter out windows that are entirely inside another window (popup menus).
	var mainWins []winInfo
	for _, w := range wins {
		isOverlay := false
		for _, other := range wins {
			if other.id == w.id {
				continue
			}
			// w is inside other if w's bounding box is within other's bounding box
			// and w is significantly smaller than other (>2x area difference)
			if w.g.x >= other.g.x && w.g.y >= other.g.y &&
				w.g.x+w.g.w <= other.g.x+other.g.w &&
				w.g.y+w.g.h <= other.g.y+other.g.h &&
				w.g.w*w.g.h < other.g.w*other.g.h/2 {
				isOverlay = true
				break
			}
		}
		if !isOverlay {
			mainWins = append(mainWins, w)
		}
	}

	// Pick the largest remaining window by ID (most recently opened).
	var bestID int
	var bestG windowGeometry
	for _, w := range mainWins {
		if w.id > bestID {
			bestID = w.id
			bestG = w.g
		}
	}
	if bestID > 0 {
		log.Printf("active window (newest): id=%d size=%dx%d", bestID, bestG.w, bestG.h)
		return bestG, true
	}
	return windowGeometry{}, false
}

// X11 reports the root window under the cursor when it is outside a client window.
func rootWindowID(disp, xauth string) int {
	cmd := exec.Command("/usr/bin/xwininfo", "-root", "-int")
	cmd.Env = withDisplay(disp, xauth)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	var id int
	fmt.Sscanf(strings.TrimSpace(string(out)), "xwininfo: Window id: %d", &id)
	return id
}

// queryWindow fetches geometry for a single window ID from the X server.
func queryWindow(disp, xauth string, id int) (windowGeometry, bool) {
	geo := exec.Command("/usr/bin/xdotool", "getwindowgeometry", fmt.Sprintf("%d", id))
	geo.Env = withDisplay(disp, xauth)
	geoOut, err := geo.Output()
	if err != nil {
		return windowGeometry{}, false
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
	if g.w == 0 || g.h == 0 {
		return windowGeometry{}, false
	}
	return g, true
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
//	letterbox_w = w  (window width stays)
//	letterbox_h = w * 9/16  (height scaled to 16:9)
//	offset_x = window.x
//	offset_y = window.y + (letterbox_h - h) / 2
//
// Fallback: if no suitable window found or the window fills the display,
// use display-level scale (like a full-screen game).
func updateWindowScale(disp, xauth string) bool {
	g, ok := getWindowGeometry(disp, xauth)
	if !ok {
		return updateScale(disp, xauth)
	}

	// On KDE (non-gamescope), always use display-level scale.
	if !isGamescopeSession() {
		return updateScale(disp, xauth)
	}

	// In gamescope: use display-level scale for full-screen or near-fullscreen windows.
	// Only apply letterbox for small windows (alerts, dialogs) smaller than 50% of display.
	dispW, dispH := getDisplaySize(disp, xauth)
	if dispW > 0 && dispH > 0 &&
		float64(g.w)*float64(g.h) >= float64(dispW)*float64(dispH)*0.5 {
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

	if g.w == 640 && g.h == 480 {
		lbH = h
		lbW = h * aspectTarget
		// Negative offset: shift viewport so TV (0,0) maps to left of visible area.
		offX = -(lbW - w) / 2.0
		offY = -18
	} else if aspectWindow >= aspectTarget {
		// Window is wider than or equal to 16:9 — height is the constraint.
		lbW = w
		lbH = w / aspectTarget
		// Negative offset: shift viewport so TV (0,0) maps to top of visible area.
		offY = -(lbH - h) / 2.0
		offX = 0
	} else {
		// Window is taller than 16:9 — width is the constraint.
		lbH = h
		lbW = h * aspectTarget
		// Negative offset: shift viewport so TV (0,0) maps to left of visible area.
		offX = -(lbW - w) / 2.0
		offY = 0
	}

	oldSx := scaleX.Load().(float64)
	oldSy := scaleY.Load().(float64)
	oldOx := offsetX.Load().(float64)
	oldOy := offsetY.Load().(float64)

	sx := lbW / tvWidth
	sy := lbH / tvHeight
	ox := float64(g.x) + offX
	oy := float64(g.y) + offY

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

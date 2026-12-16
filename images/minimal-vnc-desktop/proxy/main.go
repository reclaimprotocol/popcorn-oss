package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const websocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

var websocketBridgeSequence atomic.Uint64

func browserKioskMode() bool {
	modeFile := envDefault("BROWSER_MODE_FILE", "/tmp/popcorn-browser-mode")
	mode, err := os.ReadFile(modeFile)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(mode)) != "normal"
}

func main() {
	listen := flag.String("listen", envDefault("NOVNC_LISTEN", ":6080"), "HTTP listen address")
	vnc := flag.String("vnc", envDefault("VNC_ADDR", "127.0.0.1:5900"), "upstream VNC address")
	web := flag.String("web", envDefault("NOVNC_WEB_ROOT", "/usr/share/novnc"), "noVNC static web root")
	readyFile := flag.String("ready-file", envDefault("READY_FILE", ""), "optional file that must exist before serving noVNC")
	cdpUpstream := flag.String("cdp-upstream", envDefault("CDP_UPSTREAM_ADDR", "127.0.0.1:9223"), "upstream Chromium DevTools HTTP address")
	cdpRestrictedListen := flag.String("cdp-restricted-listen", envDefault("CDP_RESTRICTED_LISTEN", "0.0.0.0:9222"), "restricted CDP proxy listen address; empty disables it")
	cdpFullListen := flag.String("cdp-full-listen", envDefault("CDP_FULL_LISTEN", "0.0.0.0:9226"), "full CDP proxy listen address; empty disables it")
	flag.Parse()
	noiseEndpoint, err := newNoiseEndpoint()
	if err != nil {
		log.Fatal(err)
	}
	var handoff *viewerHandoff
	if noiseEndpoint.kubernetes {
		handoff, err = newViewerHandoff(noiseEndpoint.uid)
		if err != nil {
			log.Fatal(err)
		}
		noiseEndpoint.handoff = handoff
	}
	if strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != "" && strings.TrimSpace(os.Getenv("POD_NAME")) != "" {
		go noiseEndpoint.watchAllocationBinding()
		log.Printf("liveview e2ee pod key generated (%s), public key %s", noiseProtocolName, noiseEndpoint.publicKeyString())
		if err := noiseEndpoint.publishPublicKey(); err != nil {
			// Encrypted allocation will fail closed while waiting for this
			// annotation; the default transport remains available.
			log.Printf("liveview e2ee public-key publication failed: %v", err)
		}
	}

	ready := readyGate{file: *readyFile}
	servers := []*http.Server{
		{
			Addr:              *listen,
			Handler:           newViewerLease(noVNCMux(*web, *vnc, *cdpUpstream, ready, noiseEndpoint), os.Getenv("BROWSER_EVENTS_BOOTSTRAP_SECRET"), os.Getenv("POD_UID")),
			ReadHeaderTimeout: 5 * time.Second,
		},
	}

	if strings.TrimSpace(*cdpRestrictedListen) != "" {
		servers = append(servers, &http.Server{
			Addr:              *cdpRestrictedListen,
			Handler:           handoff.guard(cdpMux(*cdpUpstream, true, ready, handoff), true),
			ReadHeaderTimeout: 5 * time.Second,
		})
	}
	if strings.TrimSpace(*cdpFullListen) != "" {
		servers = append(servers, &http.Server{
			Addr:              *cdpFullListen,
			Handler:           cdpMux(*cdpUpstream, false, ready),
			ReadHeaderTimeout: 5 * time.Second,
		})
	}
	if handoff != nil {
		go handoff.watch(noiseEndpoint)
	}

	errs := make(chan error, len(servers))
	for _, server := range servers {
		server := server
		log.Printf("listening on %s", server.Addr)
		go func() {
			if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}

	log.Printf("serving noVNC from %s on %s, proxying /websockify to %s", *web, *listen, *vnc)
	if strings.TrimSpace(*cdpRestrictedListen) != "" {
		log.Printf("serving restricted CDP on %s, proxying to %s", *cdpRestrictedListen, *cdpUpstream)
	}
	if strings.TrimSpace(*cdpFullListen) != "" {
		log.Printf("serving full CDP on %s, proxying to %s", *cdpFullListen, *cdpUpstream)
	}
	log.Fatal(<-errs)
}

func noVNCMux(web, vnc, cdpUpstream string, ready readyGate, e2e ...*noiseEndpoint) http.Handler {
	mux := http.NewServeMux()
	var handoff *viewerHandoff
	if len(e2e) > 0 && e2e[0] != nil {
		handoff = e2e[0].handoff
	}
	kbd := newKbdHub()
	mux.HandleFunc("/kbd", func(w http.ResponseWriter, r *http.Request) {
		kbd.serve(w, r, ready)
	})
	// HTTP fallback while /kbd is connecting.
	mux.HandleFunc("/kbdstate", func(w http.ResponseWriter, r *http.Request) {
		if !ready.ready() {
			http.Error(w, "app is not ready", http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		state, dialog, popup := kbd.snapshot()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		var b []byte
		b = append(b, '{')
		if len(state) > 0 {
			b = append(b, []byte(`"state":`)...)
			b = append(b, state...)
		}
		if len(dialog) > 0 {
			if len(b) > 1 {
				b = append(b, ',')
			}
			b = append(b, []byte(`"dialog":`)...)
			b = append(b, dialog...)
		}
		if len(popup) > 0 {
			if len(b) > 1 {
				b = append(b, ',')
			}
			b = append(b, []byte(`"popup":`)...)
			b = append(b, popup...)
		}
		b = append(b, '}')
		_, _ = w.Write(b)
	})
	// Mobile viewport emulation: the viewer POSTs its own size so the remote
	// reflows to a real mobile layout (see emulate.go). One persistent CDP
	// manager applies it to every page target (incl. popups/new tabs). Safe
	// subset of CDP only.
	em := newEmulator(cdpUpstream, handoff)
	// JS dialogs (alert/confirm/prompt) are intercepted in emulate.go and drawn by
	// the viewer instead of by Chromium, which lays them out against the real
	// window and clips them off a narrow emulated viewport. The hub is the
	// transport (viewers already hold that socket, and it resyncs late joiners);
	// the REPLY is executed here, so the viewer sends accept/dismiss + text and
	// never a CDP method.
	em.setDialogSink(kbd.broadcastDialog)
	// An alert() stays BLOCKED until the user acknowledges it (human timing, and the
	// message can't vanish before it is read) — but only when there is somebody to
	// acknowledge it. With no viewer attached the emulator accepts immediately, so an
	// unattended session is never frozen by a dialog nobody can see.
	em.setViewerCounter(kbd.viewers)
	em.fedcm.setSink(kbd.broadcastDialog)
	// Popup windows (OAuth "Continue with Google") are fullscreened by emulate.go
	// so they are usable on a phone, which removes the window's own close button.
	// The viewer draws a replacement and asks us to close it; see emulator.closePopup.
	em.setPopupSink(kbd.broadcastPopup)
	// The extension's dialog bridge (dialog.go) is the PREFERRED path: it overrides
	// the page's dialog functions so Chromium never opens one, which removes both
	// the duplicate dialog and the machine-fast alert() return that the CDP path
	// cannot avoid. emulate.go's CDP interception stays as the fallback for dialogs
	// the bridge can't reach (beforeunload, and any page the extension didn't
	// inject into) — the two are naturally exclusive, since a dialog the bridge
	// handles never reaches Chromium at all.
	dlg := newDialogBridge(kbd)
	kbd.bridgeToken = dlg.token
	mux.HandleFunc("/dialog", dialogBridgeHandler(dlg, ready))
	// The extension tells us which document is FOCUSED (document.hasFocus() on a top
	// frame is browser-global). CDP has no equivalent for a target, and without it the
	// close affordance can only guess "newest window", which is wrong as soon as a
	// site refocuses an older one. Consumed here and never relayed: it carries a URL.
	kbd.onPublisherMsg = func(payload []byte) {
		var msg struct {
			Foreground *string `json:"foreground"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil || msg.Foreground == nil {
			return
		}
		if seq, open, changed := em.setForeground(*msg.Foreground); changed {
			em.publishPopup(seq, open)
		}
	}
	kbd.onViewerMsg = func(payload []byte) {
		var msg struct {
			DialogReply *struct {
				Seq    uint64 `json:"seq"`
				Accept bool   `json:"accept"`
				Text   string `json:"text"`
				// Which mechanism raised this dialog. The bridge and the CDP path keep
				// INDEPENDENT sequence counters, so seq alone is ambiguous — routing on
				// it would let a reply resolve the wrong mechanism's dialog. The viewer
				// echoes back the flag it was sent.
				Bridge bool `json:"bridge"`
				// FedCM account chooser (fedcm.go). Third mechanism, third flag —
				// accountIndex is meaningless to the other two.
				Fedcm        bool `json:"fedcm"`
				AccountIndex int  `json:"accountIndex"`
			} `json:"dialogReply"`
			// Close the foreground popup window. Carries only a sequence number —
			// the viewer cannot name a target, so it can only ever close the popup
			// the proxy itself advertised.
			PopupClose *struct {
				Seq uint64 `json:"seq"`
			} `json:"popupClose"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			return
		}
		if msg.PopupClose != nil {
			em.closePopup(msg.PopupClose.Seq)
			return
		}
		if msg.DialogReply == nil {
			return
		}
		// NOTHING is cleared here. An earlier version broadcast open:false before
		// validating the reply, so a delayed reply for an already-accepted alert could
		// arrive after a newer confirm/FedCM sheet had opened, tear that sheet and the
		// resync cache down, and only then fail validation — leaving Chrome blocked
		// with no visible way to answer it. Each mechanism instead clears the sheet on
		// its own confirmed close: Page.javascriptDialogClosed for the CDP path
		// (emulate.go), the unblocked bridge request (dialog.go), FedCm.dialogClosed
		// for the chooser (fedcm.go). A notification sheet needs no clear at all — it
		// is never cached for resync, and the viewer that tapped it already took it
		// down locally.
		if msg.DialogReply.Fedcm {
			em.answerFedcm(msg.DialogReply.Seq, msg.DialogReply.Accept, msg.DialogReply.AccountIndex)
			return
		}
		if msg.DialogReply.Bridge {
			dlg.answer(msg.DialogReply.Seq, msg.DialogReply.Accept, msg.DialogReply.Text)
			return
		}
		em.answerDialog(msg.DialogReply.Seq, msg.DialogReply.Accept, msg.DialogReply.Text)
	}
	emulate := emulateHTTPHandler(em, ready)
	mux.HandleFunc("/emulate", func(w http.ResponseWriter, r *http.Request) {
		emulate(w, r)
		// A viewer pushes /emulate exactly when it resizes the X screen (fit
		// enter/exit, settle), so this is the event the kiosk window follows
		// instead of a poll. See window.go.
		requestWindowFit(log.Printf, handoff)
	})
	// Boot framebuffer geometry (WIDTH x FB_HEIGHT) = the advertised desktop size
	// (the kiosk window starts there; window.go re-fits it as the screen moves).
	// The viewer reads this to cap its resize requests rather than guessing from
	// the (sticky-across-sessions) connect-time framebuffer. See
	// geometryHTTPHandler in emulate.go.
	// Declared here, assigned below: the handler is registered before the keeper
	// exists and reads it per request.
	var keeper *screenKeeper
	mux.HandleFunc("/geometry", geometryHTTPHandler(func() int {
		if keeper == nil {
			return 0
		}
		return keeper.clientCount()
	}))
	// Native touch input: the viewer streams touch points here and we dispatch
	// CDP Input.dispatchTouchEvent, so the remote page handles scroll/drag/
	// sliders/pinch itself (VNC only carries mouse). See emulate.go.
	mux.HandleFunc("/input", inputWSHandler(em, ready))
	// Keyboard diagnostics: the viewer batches structural keyboard events (never
	// field text) here so mobile keyboard issues show up in the proxy log rather
	// than requiring on-device screenshots. See klog.go.
	mux.HandleFunc("/klog", klogHTTPHandler())
	// Viewer-measured tunnel RTT (kbd/rtt-report.js): POST ingests sample batches,
	// GET ?sid= serves the per-session aggregate read at teardown for analytics.
	// Carries timestamps and integers only.
	rtstats := newRtstatsStore(log.Printf)
	mux.HandleFunc("/rtstats", rtstatsHTTPHandler(rtstats))
	// Screen-geometry hygiene: a fit/magnify viewer resizes the X screen to its own
	// layout and nothing put it back, so the next session inherited a phone-shaped
	// screen. Restore the advertised desktop size once the last viewer leaves.
	// Restore to the BOOT geometry (WIDTH x FB_HEIGHT); the kiosk window follows
	// the restored screen at the X level (window.go), in both directions.
	bootW, bootH := envInt("WIDTH", 1920), envInt("FB_HEIGHT", envInt("HEIGHT", 1080))
	keeper = newScreenKeeper(screenRestoreDelay, restoreScreenFunc(bootW, bootH, em, log.Printf))
	keeper.handoff = handoff
	handoff.onStop(keeper.stopForHandoff)
	keeper.logf = log.Printf
	// The FIRST viewer of a session must start from boot geometry, not from
	// whatever the previous session left: connecting inside the restore delay
	// cancels the pending restore, which is right for a reload but wrong for a
	// changeover (a plain viewer after a magnify session inherited a phone-shaped
	// screen forever). See resetScreenOnFirstConnect in screen.go.
	keeper.resetOnFirst = resetScreenOnFirstConnect(bootW, bootH, em, log.Printf)
	// Keep the kiosk window covering the screen whatever size viewers make it —
	// rows the window does not cover stream as the black X root. See window.go.
	go windowWatcher(log.Printf, handoff)
	mux.HandleFunc("/websockify", func(w http.ResponseWriter, r *http.Request) {
		serveWebsocket(w, r, vnc, ready, keeper)
	})
	if len(e2e) > 0 && e2e[0] != nil {
		// E2EE routes are intentionally separate from default routes. A caller
		// cannot opt out with a query parameter and the gateway only sees opaque
		// WebSocket frames.
		mux.HandleFunc("/e2e/rfb", func(w http.ResponseWriter, r *http.Request) {
			serveNoiseRFB(e2e[0], w, r, vnc, ready, keeper)
		})
		mux.HandleFunc("/e2e/control", func(w http.ResponseWriter, r *http.Request) {
			serveNoiseControlSession(e2e[0], w, r, ready, kbd, em, rtstats, kbd.onViewerMsg)
		})
	}
	mux.HandleFunc("/vnc-ws/", func(w http.ResponseWriter, r *http.Request) {
		serveWebsocket(w, r, vnc, ready, keeper)
	})
	mux.HandleFunc("/liveview-ws/", func(w http.ResponseWriter, r *http.Request) {
		serveWebsocket(w, r, vnc, ready, keeper)
	})
	mux.HandleFunc("/", staticHandler(web, ready))
	if len(e2e) > 0 && e2e[0] != nil {
		return handoff.guard(liveViewTransportGuard(e2e[0], mux), false)
	}
	return handoff.guard(mux, false)
}

// liveViewTransportGuard is the pod-boundary enforcement for encrypted
// allocations. The gateway may still know and attempt the default route, so
// route selection in the control plane is not a security boundary. Once the
// allocation carries an E2E binding, the LiveView HTTP port permits only
// static viewer assets, the two Noise endpoints, and the loopback-only browser
// dialog publisher. CDP listens separately and is deliberately outside this
// user-facing transport guard.
func liveViewTransportGuard(e *noiseEndpoint, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isPlaintextLiveViewPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if e.requiresE2E() {
			// Runtime occupancy is deliberately public and read-only. It contains
			// only boot dimensions plus the number of attached VNC clients; no
			// session identifier, control state or user data. The mobile harness
			// needs this before it provisions an enrolled session so two E2E runs
			// cannot resize the shared X screen under each other. The handler itself
			// rejects every mutating method.
			if r.URL.Path == "/geometry" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				next.ServeHTTP(w, r)
				return
			}
			if r.URL.Path == "/dialog" && isLoopbackRemote(r.RemoteAddr) {
				next.ServeHTTP(w, r)
				return
			}
			// The keyboard extension publishes focus state from INSIDE the pod
			// (ws://127.0.0.1:6080/kbd?role=pub), so it is not user-facing
			// transport. Its field rects and remote viewport are what place a tap
			// on a remote coordinate and raise the keyboard. Only the publisher
			// role passes, and publisherAllowed still demands loopback plus the
			// browser-stamped extension origin; viewers reach :6080 from outside
			// the pod and stay on the encrypted channel.
			if r.URL.Path == "/kbd" && r.URL.Query().Get("role") == "pub" && publisherAllowed(r) {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "encrypted LiveView session requires E2E transport", http.StatusForbidden)
			return
		}
		tracked := &plaintextTrackingWriter{ResponseWriter: w, endpoint: e}
		defer tracked.release()
		next.ServeHTTP(tracked, r)
	})
}

type plaintextTrackingWriter struct {
	http.ResponseWriter
	endpoint *noiseEndpoint
	cleanup  func()
}

func (w *plaintextTrackingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking unsupported")
	}
	conn, rw, err := hijacker.Hijack()
	if err == nil {
		w.cleanup = w.endpoint.trackPlaintextConn(conn)
	}
	return conn, rw, err
}

func (w *plaintextTrackingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *plaintextTrackingWriter) release() {
	if w.cleanup != nil {
		w.cleanup()
		w.cleanup = nil
	}
}

func isPlaintextLiveViewPath(p string) bool {
	switch p {
	case "/kbd", "/kbdstate", "/dialog", "/emulate", "/geometry", "/input", "/klog", "/rtstats", "/websockify":
		return true
	default:
		return strings.HasPrefix(p, "/vnc-ws/") || strings.HasPrefix(p, "/liveview-ws/")
	}
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func envDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

type readyGate struct {
	file string
}

func (g readyGate) ready() bool {
	if g.file == "" {
		return true
	}
	_, err := os.Stat(g.file)
	return err == nil
}

func serveWebsocket(w http.ResponseWriter, r *http.Request, upstream string, ready readyGate, keeper *screenKeeper) {
	if !ready.ready() {
		http.Error(w, "app is not ready", http.StatusServiceUnavailable)
		return
	}
	// Bracket the VNC session so the screen geometry a fit/magnify viewer leaves
	// behind is not inherited by the next one (see screen.go). ?keep=1 marks a
	// viewer that manages its own geometry (magnify) and opts out of the
	// first-connect boot reset — see screenKeeper.connect.
	keeper.connect(r.URL.Query().Get("keep") == "1")
	defer keeper.disconnect()
	proxyWebsocket(w, r, upstream)
}

func staticHandler(root string, ready readyGate) http.HandlerFunc {
	files := http.FileServer(http.Dir(root))
	return func(w http.ResponseWriter, r *http.Request) {
		if !ready.ready() {
			http.Error(w, "app is not ready", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/liveview.html", http.StatusFound)
			return
		}
		clean := filepath.Clean(r.URL.Path)
		if clean == "/websockify" {
			http.NotFound(w, r)
			return
		}
		// liveview.html now carries the whole inlined viewer, which inverts what the
		// right cache policy is. no-store made sense when the shell was ~8KB and the
		// content-hashed bundle beside it held the bytes; now no-store means every
		// remount re-downloads the entire viewer (a 3-mount session paid ~240KB).
		//
		// The URL is session-scoped (/liveview/<sid>/<jwt>/liveview.html), so a cached
		// entry is reusable only by the session that fetched it, and the shell cannot
		// change underneath that session — the pod runs one fixed image for its whole
		// life. `private` keeps the JWT-bearing URL out of shared caches.
		//
		// A short max-age (not no-cache) is deliberate: no-cache would still send a
		// revalidation request on every remount, and a request that can be sent is a
		// request that can hang — which is the failure this inlining exists to remove.
		// Serving remounts from cache means they issue no request at all.
		switch {
		case strings.HasSuffix(clean, "/liveview.html"):
			w.Header().Set("Cache-Control", "private, max-age=300")
		case strings.HasSuffix(clean, "/kbd-autofocus.js") || strings.HasPrefix(clean, "/kbd/"):
			w.Header().Set("Cache-Control", "no-store, max-age=0, must-revalidate")
		}
		// Serve a precompressed sibling (.br/.gz) when the client accepts that
		// encoding and the file exists on disk. The ~500KB viewer bundle is the
		// cold-start bottleneck over the tunnel; gzip cuts it ~4.5x. Falls through
		// to the raw file when there's no matching variant or Accept-Encoding.
		if enc, suffix := precompressedVariant(root, clean, r.Header.Get("Accept-Encoding")); enc != "" {
			servePrecompressed(w, r, root, clean, suffix, enc)
			return
		}
		files.ServeHTTP(w, r)
	}
}

// precompressedVariant picks the best precompressed sibling of root+clean that
// the client accepts and that exists on disk. Brotli is preferred over gzip.
// Returns (encoding, filenameSuffix) or ("","") if none applies.
func precompressedVariant(root, clean, acceptEncoding string) (string, string) {
	for _, c := range []struct{ enc, suffix string }{{"br", ".br"}, {"gzip", ".gz"}} {
		if !acceptsEncoding(acceptEncoding, c.enc) {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(clean)+c.suffix)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return c.enc, c.suffix
		}
	}
	return "", ""
}

// acceptsEncoding reports whether the Accept-Encoding header actually accepts
// enc. q-values are honoured: "gzip;q=0" means the client refuses gzip, so
// treating the bare presence of the token as acceptance (as this did) served a
// precompressed variant against an explicit refusal — and a client that cannot
// decode it then fails to load the viewer bundle at all. An explicit entry wins
// over "*", which stands in for everything not named (RFC 9110 §12.5.3).
func acceptsEncoding(header, enc string) bool {
	wildcard := -1.0 // < 0 = no "*" entry seen
	for _, part := range strings.Split(header, ",") {
		token, q := parseEncodingPref(part)
		if token == "" {
			continue
		}
		if strings.EqualFold(token, enc) {
			return q > 0
		}
		if token == "*" && wildcard < 0 {
			wildcard = q
		}
	}
	if wildcard >= 0 {
		return wildcard > 0
	}
	return false
}

// parseEncodingPref splits one Accept-Encoding element into its coding and
// quality. A missing or unparsable q is 1 (the default), so a malformed
// parameter never silently disables an encoding the client asked for.
func parseEncodingPref(part string) (string, float64) {
	token, params := part, ""
	if i := strings.IndexByte(part, ';'); i >= 0 {
		token, params = part[:i], part[i+1:]
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", 0
	}
	for _, p := range strings.Split(params, ";") {
		p = strings.TrimSpace(p)
		if !strings.HasPrefix(strings.ToLower(p), "q=") {
			continue
		}
		if v, err := strconv.ParseFloat(strings.TrimSpace(p[2:]), 64); err == nil {
			return token, v
		}
	}
	return token, 1
}

// servePrecompressed streams the precompressed sibling with the ORIGINAL file's
// content type (not the .gz/.br) plus Content-Encoding/Vary, letting the browser
// transparently decompress. http.ServeContent handles Content-Length and
// conditional/range requests; any Cache-Control already set is preserved.
func servePrecompressed(w http.ResponseWriter, r *http.Request, root, clean, suffix, enc string) {
	p := filepath.Join(root, filepath.FromSlash(clean)+suffix)
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(clean))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Encoding", enc)
	w.Header().Set("Vary", "Accept-Encoding")
	http.ServeContent(w, r, filepath.Base(clean), fi.ModTime(), f)
}

func cdpMux(upstream string, restricted bool, ready readyGate, handoff ...*viewerHandoff) http.Handler {
	handler := &cdpHandler{
		upstream:   upstream,
		restricted: restricted,
		ready:      ready,
		allowed:    allowedCDPCommands(),
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
	if restricted && len(handoff) > 0 {
		handler.handoff = handoff[0]
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handler.serve)
	return mux
}

type cdpHandler struct {
	handoff    *viewerHandoff
	upstream   string
	restricted bool
	ready      readyGate
	allowed    map[string]bool
	client     *http.Client
}

func (h *cdpHandler) serve(w http.ResponseWriter, r *http.Request) {
	setCDPHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if !h.ready.ready() {
		http.Error(w, "app is not ready", http.StatusServiceUnavailable)
		return
	}

	if isWebsocketRequest(r) {
		h.proxyWebsocket(w, r)
		return
	}

	path := strings.TrimSuffix(r.URL.Path, "/")
	switch path {
	case "/json/version":
		h.proxyJSON(w, r, "/json/version")
	case "/json", "/json/list":
		h.proxyJSON(w, r, "/json")
	default:
		http.NotFound(w, r)
	}
}

func setCDPHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "*")
}

func (h *cdpHandler) proxyJSON(w http.ResponseWriter, r *http.Request, chromePath string) {
	upstreamURL := h.httpURL(chromePath)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		http.Error(w, "failed to build browser request", http.StatusInternalServerError)
		return
	}

	resp, err := h.client.Do(req)
	if err != nil {
		http.Error(w, "failed to fetch from browser", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		http.Error(w, fmt.Sprintf("browser returned status %d", resp.StatusCode), http.StatusBadGateway)
		return
	}

	var raw any
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 16*1024*1024))
	if err := decoder.Decode(&raw); err != nil {
		http.Error(w, "failed to parse browser response", http.StatusBadGateway)
		return
	}

	rewriteChromeURLs(raw, h.host(), externalCDPURLFromRequest(r))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(raw)
}

func (h *cdpHandler) proxyWebsocket(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	upstreamURL, err := h.websocketURL(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	upstreamConn, upstreamReader, err := dialWebsocket(upstreamURL)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to connect to CDP upstream: %v", err), http.StatusBadGateway)
		return
	}
	if h.handoff == nil {
		stopUpstream := context.AfterFunc(r.Context(), func() { _ = upstreamConn.Close() })
		defer stopUpstream()
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}

	clientConn, rw, err := hijacker.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\n")
	_, _ = fmt.Fprintf(rw, "Upgrade: websocket\r\n")
	_, _ = fmt.Fprintf(rw, "Connection: Upgrade\r\n")
	_, _ = fmt.Fprintf(rw, "Sec-WebSocket-Accept: %s\r\n", websocketAccept(key))
	var extensions string
	var takeover bool
	// Only the gateway sets this prefix. Sidecars in the same pod offer
	// compression too, but over loopback it would cost CPU and save nothing.
	viaGateway := r.Header.Get("X-Forwarded-Prefix") != ""
	if !h.restricted && viaGateway && shimFlag("CDP_WS_COMPRESSION", false) {
		extensions, takeover = negotiateDeflate(r.Header)
	}
	if extensions != "" {
		_, _ = fmt.Fprintf(rw, "Sec-WebSocket-Extensions: %s\r\n", extensions)
	}
	_, _ = fmt.Fprint(rw, "\r\n")
	_ = rw.Flush()

	bridge := &cdpBridge{
		handoff:        h.handoff,
		client:         clientConn,
		clientReader:   rw.Reader,
		upstream:       upstreamConn,
		upstreamReader: upstreamReader,
		restricted:     h.restricted,
		allowed:        h.allowed,
	}
	if extensions != "" {
		bridge.deflate = &messageDeflater{takeover: takeover}
		bridge.inflate = &messageInflater{max: maxWSFrame}
	}
	if !h.restricted && runtimeShimEnabled() {
		bridge.shim = newRuntimeShim(bridge)
	}
	if h.restricted || !viaGateway {
		bridge.run()
		return
	}
	started := time.Now()
	log.Printf("[cdp] open compressed=%t", extensions != "")
	bridge.run()
	bridge.dropCompression()
	bridge.clientMu.Lock()
	sent, sentWire := bridge.sentBytes, bridge.sentWireBytes
	bridge.clientMu.Unlock()
	log.Printf("[cdp] close compressed=%t seconds=%.1f ended_by=%s sent=%d sent_wire=%d received=%d received_wire=%d",
		extensions != "", time.Since(started).Seconds(), bridge.endedBy, sent, sentWire, bridge.receivedBytes, bridge.receivedWireBytes)
}

func (h *cdpHandler) websocketURL(r *http.Request) (string, error) {
	path := r.URL.Path
	rawQuery := r.URL.RawQuery
	if !strings.HasPrefix(path, "/devtools/") {
		versionURL := h.httpURL("/json/version")
		resp, err := h.client.Get(versionURL)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("browser returned status %d", resp.StatusCode)
		}
		var payload struct {
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
			return "", err
		}
		if payload.WebSocketDebuggerURL == "" {
			return "", fmt.Errorf("browser response missing webSocketDebuggerUrl")
		}
		return payload.WebSocketDebuggerURL, nil
	}

	u := url.URL{Scheme: "ws", Host: h.host(), Path: path, RawQuery: rawQuery}
	return u.String(), nil
}

func (h *cdpHandler) httpURL(path string) string {
	u := url.URL{Scheme: "http", Host: h.host(), Path: path}
	return u.String()
}

func (h *cdpHandler) host() string {
	raw := strings.TrimSpace(h.upstream)
	if raw == "" {
		return "127.0.0.1:9223"
	}
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err == nil && parsed.Host != "" {
			return parsed.Host
		}
	}
	return raw
}

var chromeURLFields = []string{"webSocketDebuggerUrl", "devtoolsFrontendUrl"}

type externalCDPURL struct {
	host            string
	prefix          string
	webSocketScheme string
}

func externalCDPURLFromRequest(r *http.Request) externalCDPURL {
	host := firstForwardedValue(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}

	proto := firstForwardedValue(r.Header.Get("X-Forwarded-Proto"))
	if proto == "" {
		proto = r.URL.Scheme
	}

	return externalCDPURL{
		host:            host,
		prefix:          cleanForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")),
		webSocketScheme: webSocketSchemeForProto(proto),
	}
}

func firstForwardedValue(value string) string {
	if value == "" {
		return ""
	}
	return strings.TrimSpace(strings.Split(value, ",")[0])
}

func cleanForwardedPrefix(prefix string) string {
	prefix = firstForwardedValue(prefix)
	if prefix == "" || prefix == "/" {
		return ""
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	prefix = path.Clean(prefix)
	if prefix == "/" {
		return ""
	}
	return strings.TrimRight(prefix, "/")
}

func webSocketSchemeForProto(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "https", "wss":
		return "wss"
	default:
		return "ws"
	}
}

func rewriteChromeURLs(v any, chromeHost string, external externalCDPURL) {
	switch val := v.(type) {
	case map[string]any:
		for _, field := range chromeURLFields {
			if s, ok := val[field].(string); ok {
				val[field] = rewriteChromeURL(s, chromeHost, external)
			}
		}
		for _, nested := range val {
			rewriteChromeURLs(nested, chromeHost, external)
		}
	case []any:
		for _, item := range val {
			rewriteChromeURLs(item, chromeHost, external)
		}
	}
}

func rewriteChromeURL(raw, chromeHost string, external externalCDPURL) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}

	if parsed.Host == chromeHost {
		parsed.Host = external.host
		if parsed.Scheme == "ws" || parsed.Scheme == "wss" {
			parsed.Scheme = external.webSocketScheme
		}
		parsed.Path = joinURLPrefix(external.prefix, parsed.Path)
	}

	if wsParam := parsed.Query().Get("ws"); wsParam != "" {
		rewritten := rewriteCDPWebSocketParam(wsParam, chromeHost, external)
		if rewritten == wsParam {
			return parsed.String()
		}
		q := parsed.Query()
		q.Set("ws", rewritten)
		parsed.RawQuery = q.Encode()
	}

	return parsed.String()
}

func rewriteCDPWebSocketParam(raw, chromeHost string, external externalCDPURL) string {
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Host == chromeHost {
		parsed.Host = external.host
		if parsed.Scheme == "ws" || parsed.Scheme == "wss" {
			parsed.Scheme = external.webSocketScheme
		}
		parsed.Path = joinURLPrefix(external.prefix, parsed.Path)
		return parsed.String()
	}

	if raw == chromeHost || strings.HasPrefix(raw, chromeHost+"/") {
		suffix := strings.TrimPrefix(raw, chromeHost)
		return external.host + joinURLPrefix(external.prefix, suffix)
	}

	return raw
}

func joinURLPrefix(prefix, rawPath string) string {
	if prefix == "" {
		if rawPath == "" {
			return "/"
		}
		return rawPath
	}
	if rawPath == "" || rawPath == "/" {
		return prefix
	}
	return path.Join(prefix, rawPath)
}

type cdpBridge struct {
	handoff        *viewerHandoff
	retained       atomic.Bool
	inputFailed    atomic.Bool
	decision       chan struct{}
	outputFailure  chan struct{}
	client         net.Conn
	clientReader   *bufio.Reader
	upstream       net.Conn
	upstreamReader *bufio.Reader
	restricted     bool
	allowed        map[string]bool
	clientMu       sync.Mutex
	upstreamMu     sync.Mutex
	shim           *runtimeShim
	// With the shim, a text message split across frames is joined before it
	// is read: a command sent in pieces must not pass uninspected.
	clientText   textAssembler
	upstreamText textAssembler
	// Set together when the client negotiated permessage-deflate.
	deflate *messageDeflater // guarded by clientMu
	inflate *messageInflater
	// Payload bytes before and after compression, for the connection log.
	sentBytes, sentWireBytes         int64 // guarded by clientMu
	receivedBytes, receivedWireBytes int64 // owned by copyClientToUpstream
	endedBy                          string
}

// writeClient sends one frame to the client. Every client write goes through
// here, so that compressed messages keep the order they were compressed in.
func (b *cdpBridge) writeClient(opcode byte, payload []byte, fin bool) error {
	b.clientMu.Lock()
	defer b.clientMu.Unlock()
	rsv1 := false
	b.sentBytes += int64(len(payload))
	defer func() { b.sentWireBytes += int64(len(payload)) }()
	if b.deflate != nil && opcode < 0x8 {
		defer b.deflate.release()
		var err error
		if payload, rsv1, err = b.deflate.frame(opcode, payload, fin); err != nil {
			return err
		}
	}
	return writeFrameLocked(b.client, opcode, payload, false, fin, rsv1)
}

// dropCompression frees the compression state once run has returned and the
// client is closed. Shim goroutines can hold the bridge for seconds longer.
func (b *cdpBridge) dropCompression() {
	b.clientMu.Lock()
	defer b.clientMu.Unlock()
	b.deflate, b.inflate = nil, nil
}

func (b *cdpBridge) run() {
	inputDone, outputDone := make(chan struct{}), make(chan struct{})
	b.decision, b.outputFailure = make(chan struct{}), make(chan struct{}, 1)
	go func() {
		defer close(inputDone)
		b.copyClientToUpstream()
	}()
	go func() {
		defer close(outputDone)
		defer b.upstream.Close()
		b.copyUpstreamToClient()
	}()
	var cutoff <-chan struct{}
	if b.handoff != nil {
		cutoff = b.handoff.stop
	}
	select {
	case <-inputDone:
		b.endedBy = "client"
		if b.inputFailed.Load() {
			b.endedBy = "browser"
		}
	case <-outputDone:
		b.endedBy = "browser"
	case <-b.outputFailure:
		b.endedBy = "client"
	case <-cutoff:
		b.endedBy = "handoff"
	}
	_ = b.client.Close()
	// Choose normal teardown versus retained ownership under the same lock as
	// the cutoff. A normal disconnect must not leave an orphan CDP owner; a
	// handoff must not detach the owner of viewer-set emulation overrides.
	if b.handoff != nil {
		b.handoff.mu.Lock()
		if b.handoff.stopped {
			b.retained.Store(true)
		} else {
			_ = b.upstream.Close()
		}
		b.handoff.mu.Unlock()
	} else {
		_ = b.upstream.Close()
	}
	close(b.decision)
	<-inputDone
	if b.retained.Load() {
		select {
		case <-outputDone:
			b.handoff.failPreservation()
		default:
		}
		if b.inputFailed.Load() {
			// A failed frame write can leave an incomplete websocket frame. It
			// is not safe to reuse that stream, or to claim state preservation.
			b.handoff.failPreservation()
			_ = b.upstream.Close()
			<-outputDone
		}
		// The existing reader now owns this inert connection until browser EOF
		// or process teardown. It only discards replies and answers WS pings;
		// it never attaches targets, retries or emits browser commands.
		return
	}
	<-outputDone
}

func (b *cdpBridge) forwardClientFrame(opcode byte, payload []byte, fin bool) error {
	return b.handoff.forward(func() error {
		if b.handoff != nil {
			_ = b.upstream.SetWriteDeadline(time.Now().Add(5 * time.Second))
		}
		err := writeFrameToConn(b.upstream, &b.upstreamMu, opcode, payload, true, fin)
		if err != nil {
			b.inputFailed.Store(true)
		} else if b.handoff != nil {
			_ = b.upstream.SetWriteDeadline(time.Time{})
		}
		return err
	})
}

func (b *cdpBridge) forwardResponse(opcode byte, payload []byte, fin bool) bool {
	if b.retained.Load() {
		return true
	}
	if err := b.writeClient(opcode, payload, fin); err == nil {
		return true
	}
	if b.decision == nil {
		return false // direct bridge unit tests do not run the owner lifecycle
	}
	select {
	case b.outputFailure <- struct{}{}:
	default:
	}
	<-b.decision
	return b.retained.Load()
}

func (b *cdpBridge) copyClientToUpstream() {
	for {
		// The restricted port is the client-reachable one, so it gets the tight cap; the full port is internal
		// and may legitimately carry a large command (an intercepted-request body, a big injected script).
		max := uint64(maxWSFrame)
		if b.restricted {
			max = maxRestrictedCDPFrame
		}
		rsv1 := false
		if b.inflate != nil {
			first, err := b.clientReader.Peek(1)
			if err != nil {
				return
			}
			rsv1 = first[0]&0x40 != 0
		}
		fin, opcode, payload, err := readFrameLimit(b.clientReader, max)
		if err != nil {
			return
		}
		b.receivedWireBytes += int64(len(payload))
		if b.inflate != nil && opcode <= 0x2 {
			var held bool
			if opcode, payload, fin, held, err = b.inflate.next(rsv1, opcode, payload, fin); err != nil {
				log.Printf("[cdp] closing on a compressed message: %v", err)
				code := []byte{0x03, 0xEA}
				if errors.Is(err, errInflateTooLarge) {
					code = []byte{0x03, 0xF1}
				}
				_ = b.writeClient(0x8, code, true)
				return
			}
			if held {
				continue
			}
		}
		b.receivedBytes += int64(len(payload))

		switch opcode {
		case 0x0, 0x1, 0x2:
			if b.restricted && (opcode == 0x0 || opcode == 0x2 || (opcode == 0x1 && !fin)) {
				_ = b.writeClient(0x8, []byte{0x03, 0xF0}, true)
				return
			}
			if b.restricted && opcode == 0x1 {
				allowed, response := b.filterCDPCommand(payload)
				if !allowed {
					if len(response) > 0 {
						_ = b.writeClient(0x1, response, true)
					}
					continue
				}
			}
			if b.shim != nil {
				var held bool
				if opcode, payload, fin, held, err = b.clientText.next(opcode, payload, fin); err != nil {
					_ = b.writeClient(0x8, []byte{0x03, 0xF1}, true)
					return
				}
				if held || (opcode == 0x1 && !b.shim.fromClient(payload)) {
					continue
				}
			}
			if err := b.forwardClientFrame(opcode, payload, fin); err != nil {
				return
			}
		case 0x8:
			_ = b.forwardClientFrame(0x8, payload, true)
			return
		case 0x9:
			_ = b.writeClient(0xA, payload, true)
		case 0xA:
		default:
			_ = b.writeClient(0x8, []byte{0x03, 0xEA}, true)
			return
		}
	}
}

func (b *cdpBridge) copyUpstreamToClient() {
	for {
		// Chromium's own responses — the one direction that is genuinely large (screenshots, response bodies).
		fin, opcode, payload, err := readFrameLimit(b.upstreamReader, maxWSFrame)
		if err != nil {
			return
		}

		switch opcode {
		case 0x0, 0x1, 0x2:
			if b.shim != nil {
				var held bool
				if opcode, payload, fin, held, err = b.upstreamText.next(opcode, payload, fin); err != nil {
					return
				}
				if held {
					continue
				}
				if opcode == 0x1 && !b.shim.fromUpstream(payload) {
					b.shim.flushAfter()
					continue
				}
			}
			if !b.forwardResponse(opcode, payload, fin) {
				return
			}
			if b.shim != nil {
				b.shim.flushAfter()
			}
		case 0x8:
			_ = b.forwardResponse(0x8, payload, true)
			return
		case 0x9:
			_ = writeFrameToConn(b.upstream, &b.upstreamMu, 0xA, payload, true, true)
		case 0xA:
		default:
			_ = b.writeClient(0x8, []byte{0x03, 0xEA}, true)
			return
		}
	}
}

func (b *cdpBridge) filterCDPCommand(payload []byte) (bool, []byte) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil || msg.Method == "" {
		return true, nil
	}
	if b.allowed[msg.Method] {
		return true, nil
	}

	if len(msg.ID) == 0 {
		return false, nil
	}

	response := bytes.Buffer{}
	response.WriteString(`{"id":`)
	response.Write(msg.ID)
	response.WriteString(`,"error":{"code":-32000,"message":"Command not allowed"}}`)
	return false, response.Bytes()
}

func allowedCDPCommands() map[string]bool {
	return map[string]bool{
		"Input.enable":             true,
		"Input.insertText":         true,
		"Input.dispatchKeyEvent":   true,
		"Input.dispatchMouseEvent": true,
		"Input.dispatchTouchEvent": true,

		"Emulation.setDeviceMetricsOverride":   true,
		"Emulation.setVisibleSize":             true,
		"Emulation.setTouchEmulationEnabled":   true,
		"Emulation.clearDeviceMetricsOverride": true,

		"DOM.enable":             true,
		"DOM.getNodeForLocation": true,
		"DOM.describeNode":       true,

		"Browser.getVersion": true,

		"Target.setAutoAttach":  true,
		"Target.attachToTarget": true,
		"Target.closeTarget":    true,
		"Target.getTargets":     true,

		"Page.enable": true,
		"Page.reload": true,
	}
}

func dialWebsocket(rawURL string) (net.Conn, *bufio.Reader, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	if parsed.Scheme != "ws" {
		return nil, nil, fmt.Errorf("unsupported websocket scheme: %s", parsed.Scheme)
	}

	conn, err := net.DialTimeout("tcp", parsed.Host, 5*time.Second)
	if err != nil {
		return nil, nil, err
	}

	key, err := websocketKey()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}

	requestURI := parsed.RequestURI()
	if requestURI == "" {
		requestURI = "/"
	}

	_, err = fmt.Fprintf(conn,
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n",
		requestURI,
		parsed.Host,
		key,
	)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("websocket upgrade failed: %s", resp.Status)
	}

	return conn, reader, nil
}

func websocketKey() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw[:]), nil
}

func proxyWebsocket(w http.ResponseWriter, r *http.Request, upstream string) {
	sid := websocketDiagSID(r)
	if !isWebsocketRequest(r) {
		if sid != "" {
			log.Printf("[websockify sid=%s] rejected: websocket upgrade required", sid)
		}
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return
	}

	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		if sid != "" {
			log.Printf("[websockify sid=%s] rejected: missing Sec-WebSocket-Key", sid)
		}
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	vncConn, err := net.DialTimeout("tcp", upstream, 5*time.Second)
	if err != nil {
		if sid != "" {
			log.Printf("[websockify sid=%s] VNC dial %s failed: %v", sid, upstream, err)
		}
		http.Error(w, fmt.Sprintf("failed to connect to VNC upstream: %v", err), http.StatusBadGateway)
		return
	}
	stopUpstream := context.AfterFunc(r.Context(), func() { _ = vncConn.Close() })
	defer stopUpstream()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		if sid != "" {
			log.Printf("[websockify sid=%s] rejected: hijacking unsupported", sid)
		}
		_ = vncConn.Close()
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}

	clientConn, rw, err := hijacker.Hijack()
	if err != nil {
		if sid != "" {
			log.Printf("[websockify sid=%s] client hijack failed: %v", sid, err)
		}
		_ = vncConn.Close()
		return
	}

	// TCP keepalive is a second-layer half-open detector beneath the app-level
	// WS pings below: on mobile the carrier NAT / wss tunnel silently drops an
	// idle mapping, and without this the next keystroke writes into a black hole
	// that TCP retries for minutes before erroring.
	if tcp, ok := clientConn.(*net.TCPConn); ok {
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(wsKeepAlivePeriod)
	}

	accept := websocketAccept(key)
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\n")
	_, _ = fmt.Fprintf(rw, "Upgrade: websocket\r\n")
	_, _ = fmt.Fprintf(rw, "Connection: Upgrade\r\n")
	_, _ = fmt.Fprintf(rw, "Sec-WebSocket-Accept: %s\r\n", accept)
	_, _ = fmt.Fprint(rw, "\r\n")
	_ = rw.Flush()

	bridge := &wsBridge{
		client: clientConn,
		reader: rw.Reader,
		vnc:    vncConn,
	}
	bridgeID := websocketBridgeSequence.Add(1)
	if sid != "" {
		log.Printf("[websockify sid=%s bridge=%d] upgraded upstream=%s", sid, bridgeID, upstream)
	}
	result := bridge.run()
	if sid != "" {
		if result.closeCode != 0 {
			log.Printf("[websockify sid=%s bridge=%d] closed direction=%s code=%d reason=%q", sid, bridgeID, result.direction, result.closeCode, result.closeReason)
		} else {
			log.Printf("[websockify sid=%s bridge=%d] closed direction=%s err=%v", sid, bridgeID, result.direction, result.err)
		}
	}
}

func websocketDiagSID(r *http.Request) string {
	return klogSanitize(r.URL.Query().Get("diag_sid"), 24)
}

func isWebsocketRequest(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		headerContainsToken(r.Header.Get("Connection"), "upgrade")
}

func headerContainsToken(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

func websocketAccept(key string) string {
	sum := sha1.Sum([]byte(key + websocketGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Liveness tuning for the /websockify bridge. An idle viewer (reading a static
// page) generates zero RFB traffic for minutes, so we drive our own keepalive:
//   - wsPingInterval: server->client WS pings keep both NAT directions and the
//     wss tunnel warm; browsers auto-pong, which refreshes the read deadline.
//   - wsClientReadDeadline: reap a half-open client that has gone silent (no
//     data, no pong) so the VNC side is freed and the client's own reconnect
//     loop can restore the session. Must exceed wsPingInterval*2 like /kbd.
//   - wsWriteDeadline: bound a stalled frame write so a dead client can't pin
//     the VNC->client goroutine.
//   - wsKeepAlivePeriod: TCP-level keepalive as a second-layer detector.
const (
	wsPingInterval       = 25 * time.Second
	wsClientReadDeadline = 75 * time.Second
	wsWriteDeadline      = 10 * time.Second
	wsKeepAlivePeriod    = 30 * time.Second
)

type wsBridge struct {
	client net.Conn
	reader *bufio.Reader
	vnc    net.Conn
	mu     sync.Mutex
}

type wsBridgeResult struct {
	direction   string
	err         error
	closeCode   int
	closeReason string
}

func (b *wsBridge) run() wsBridgeResult {
	done := make(chan wsBridgeResult, 2)
	stopPing := make(chan struct{})

	go func() {
		done <- b.copyWebsocketToVNC()
	}()

	go func() {
		done <- b.copyVNCToWebsocket()
	}()

	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		b.pingLoop(stopPing)
	}()

	result := <-done
	close(stopPing)
	_ = b.client.Close()
	_ = b.vnc.Close()
	<-done
	<-pingDone
	return result
}

// pingLoop sends server->client WS pings so idle-but-alive connections stay warm
// and half-open ones surface as a failed write. Stops when the bridge tears down.
func (b *wsBridge) pingLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := b.writeFrame(0x9, nil); err != nil {
				return
			}
		}
	}
}

func (b *wsBridge) copyWebsocketToVNC() wsBridgeResult {
	for {
		// Refresh the read deadline on every frame (client keystrokes AND the
		// auto-pongs to our pings count as liveness), so a silent half-open
		// client is torn down within wsClientReadDeadline instead of lingering.
		_ = b.client.SetReadDeadline(time.Now().Add(wsClientReadDeadline))
		_, opcode, payload, err := readFrameLimit(b.reader, maxRFBClientFrame)
		if errors.Is(err, errFrameTooLarge) {
			continue // e.g. an enormous clipboard paste: drop the message, keep the session
		}
		if err != nil {
			return wsBridgeResult{direction: "client-read", err: err}
		}

		switch opcode {
		case 0x0, 0x1, 0x2:
			if len(payload) == 0 {
				continue
			}
			if _, err := b.vnc.Write(payload); err != nil {
				return wsBridgeResult{direction: "vnc-write", err: err}
			}
		case 0x8:
			_ = b.writeFrame(0x8, payload)
			code, reason := websocketCloseInfo(payload)
			return wsBridgeResult{direction: "client-close", closeCode: code, closeReason: reason}
		case 0x9:
			_ = b.writeFrame(0xA, payload)
		case 0xA:
		default:
			_ = b.writeFrame(0x8, []byte{0x03, 0xEA})
			return wsBridgeResult{direction: "client-protocol", err: fmt.Errorf("unsupported opcode %d", opcode)}
		}
	}
}

func (b *wsBridge) copyVNCToWebsocket() wsBridgeResult {
	buf := make([]byte, 32*1024)
	for {
		n, err := b.vnc.Read(buf)
		if n > 0 {
			if writeErr := b.writeFrame(0x2, buf[:n]); writeErr != nil {
				return wsBridgeResult{direction: "client-write", err: writeErr}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = b.writeFrame(0x8, nil)
			}
			return wsBridgeResult{direction: "vnc-read", err: err}
		}
	}
}

func websocketCloseInfo(payload []byte) (int, string) {
	if len(payload) < 2 {
		return 0, ""
	}
	code := int(binary.BigEndian.Uint16(payload[:2]))
	return code, klogSanitize(string(payload[2:]), 120)
}

func (b *wsBridge) writeFrame(opcode byte, payload []byte) error {
	_ = b.client.SetWriteDeadline(time.Now().Add(wsWriteDeadline))
	return writeFrameToConn(b.client, &b.mu, opcode, payload, false, true)
}

func writeFrameToConn(conn net.Conn, mu *sync.Mutex, opcode byte, payload []byte, masked bool, fin bool) error {
	mu.Lock()
	defer mu.Unlock()
	return writeFrameLocked(conn, opcode, payload, masked, fin, false)
}

// writeFrameLocked writes one frame; the caller holds the connection's write
// lock. rsv1 marks the first frame of a compressed message.
func writeFrameLocked(conn net.Conn, opcode byte, payload []byte, masked, fin, rsv1 bool) error {
	first := opcode & 0x0F
	if fin {
		first |= 0x80
	}
	if rsv1 {
		first |= 0x40
	}
	header := []byte{first}
	length := len(payload)
	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	switch {
	case length < 126:
		header = append(header, maskBit|byte(length))
	case length <= 0xFFFF:
		header = append(header, maskBit|126, byte(length>>8), byte(length))
	default:
		header = append(header, maskBit|127)
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(length))
		header = append(header, size[:]...)
	}

	if masked {
		var mask [4]byte
		if _, err := rand.Read(mask[:]); err != nil {
			return err
		}
		header = append(header, mask[:]...)
		maskedPayload := make([]byte, len(payload))
		for i := range payload {
			maskedPayload[i] = payload[i] ^ mask[i%4]
		}
		payload = maskedPayload
	}

	if _, err := conn.Write(header); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := conn.Write(payload)
	return err
}

// Per-direction frame ceilings: only trusted peers get the big one.
const (
	// Chromium's CDP responses (screenshots, response bodies) and the internal-only full-CDP port.
	maxWSFrame = 64 * 1024 * 1024
	// Client->server RFB is keys and pointer moves; only ClientCutText (a paste) varies. The framebuffer
	// travels the other way and never passes through readFrame at all.
	maxRFBClientFrame = 1024 * 1024
	// Restricted CDP is the client-reachable port; its allowlist tops out at Input.insertText.
	maxRestrictedCDPFrame = 1024 * 1024
)

// errFrameTooLarge means the frame exceeded the caller's limit and its body was drained. The connection is
// still usable — callers that treat an oversized frame as noise (see /kbd, /input, RFB) skip and read on.
var errFrameTooLarge = errors.New("websocket frame too large")

// readFrame decodes at the transport ceiling; production readers pass their own limit instead.
func readFrame(r *bufio.Reader) (bool, byte, []byte, error) {
	return readFrameLimit(r, maxWSFrame)
}

// readFrameLimit rejects an over-max frame from the LENGTH HEADER, before allocating. That ordering is the
// point: /kbd and /input used to allocate at the 64 MiB ceiling and only then check their own limit, so a
// few concurrent clients could each make us allocate 64 MiB on a lie.
func readFrameLimit(r *bufio.Reader, max uint64) (bool, byte, []byte, error) {
	first, err := r.ReadByte()
	if err != nil {
		return false, 0, nil, err
	}
	second, err := r.ReadByte()
	if err != nil {
		return false, 0, nil, err
	}

	fin := first&0x80 != 0
	opcode := first & 0x0F
	masked := second&0x80 != 0
	length := uint64(second & 0x7F)

	switch length {
	case 126:
		var buf [2]byte
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(buf[:]))
	case 127:
		var buf [8]byte
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(buf[:])
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}

	// Over the limit: DISCARD the body by streaming it to io.Discard (constant memory, no allocation on a
	// lie) and report errFrameTooLarge. Draining keeps the stream framed, so a caller that wants the old
	// "ignore this frame" behaviour can continue reading instead of dropping the connection.
	if length > max {
		if _, err := io.CopyN(io.Discard, r, int64(length)); err != nil {
			return false, 0, nil, err
		}
		return false, 0, nil, fmt.Errorf("%w: %d (max %d)", errFrameTooLarge, length, max)
	}

	payload := make([]byte, int(length))
	if _, err := io.ReadFull(r, payload); err != nil {
		return false, 0, nil, err
	}

	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}

	return fin, opcode, payload, nil
}

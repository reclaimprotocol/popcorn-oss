package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNegotiateDeflate(t *testing.T) {
	const base = "permessage-deflate; client_no_context_takeover"
	for _, tc := range []struct {
		offer, want string
		takeover    bool
	}{
		{"", "", false},
		{"x-webkit-deflate-frame", "", false},
		{"permessage-deflate", base, true},
		{"permessage-deflate; client_max_window_bits", base, true},
		{"permessage-deflate; client_no_context_takeover; client_max_window_bits=12", base, true},
		{"permessage-deflate; server_no_context_takeover", base + "; server_no_context_takeover", false},
		{`permessage-deflate; server_max_window_bits="15"`, base + "; server_max_window_bits=15", true},
		{"permessage-deflate; server_max_window_bits=10", "", false},
		{"permessage-deflate; server_max_window_bits=10, permessage-deflate", base, true},
		{"permessage-deflate; unknown", "", false},
		{"permessage-deflate; client_max_window_bits=8", base, true},
		{"permessage-deflate; client_max_window_bits=99", "", false},
		{"permessage-deflate; client_max_window_bits=7", "", false},
		{"permessage-deflate; client_max_window_bits=08", "", false},
		{"permessage-deflate; client_max_window_bits=", "", false},
		{"permessage-deflate; client_max_window_bits; client_max_window_bits", "", false},
	} {
		header := http.Header{}
		if tc.offer != "" {
			header.Set("Sec-WebSocket-Extensions", tc.offer)
		}
		got, takeover := negotiateDeflate(header)
		if got != tc.want || takeover != tc.takeover {
			t.Errorf("offer %q: got %q takeover=%v, want %q takeover=%v", tc.offer, got, takeover, tc.want, tc.takeover)
		}
	}
}

// The examples in RFC 7692 section 7.2.3, so the reader is checked against
// bytes this package did not produce.
func TestInflateRFCVectors(t *testing.T) {
	for name, wire := range map[string][]byte{
		"compressed":  {0xf2, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00},
		"stored":      {0x00, 0x05, 0x00, 0xfa, 0xff, 0x48, 0x65, 0x6c, 0x6c, 0x6f, 0x00},
		"final block": {0xf3, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00, 0x00},
		"two blocks":  {0xf2, 0x48, 0x05, 0x00, 0x00, 0x00, 0xff, 0xff, 0xca, 0xc9, 0xc9, 0x07, 0x00},
	} {
		m := &messageInflater{max: maxWSFrame}
		_, got, fin, held, err := m.next(true, 1, wire, true)
		if err != nil || held || !fin || string(got) != "Hello" {
			t.Errorf("%s: got %q fin=%v held=%v err=%v", name, got, fin, held, err)
		}
	}
}

// RFC 7692 section 7.2.1 lets a sender end any block with BFINAL and go on. The
// parts are one stream, so a later part may refer back into an earlier one.
func TestInflateContinuesPastFinalBlocks(t *testing.T) {
	parts := []string{`{"id":1,"method":"Page.navigate",`, `"params":{"method":"Page.navigate"}`, `}`}
	whole := strings.Join(parts, "")
	var wire bytes.Buffer
	sent := ""
	for _, part := range parts {
		w, err := flate.NewWriterDict(&wire, 9, []byte(sent))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(part))
		_ = w.Close()
		sent += part
	}
	wire.WriteByte(0x00)

	m := &messageInflater{max: uint64(len(whole))}
	if _, got, _, _, err := m.next(true, 1, wire.Bytes(), true); err != nil || string(got) != whole {
		t.Fatalf("got %q, %v", got, err)
	}
	m = &messageInflater{max: uint64(len(whole)) - 1}
	if _, _, _, _, err := m.next(true, 1, wire.Bytes(), true); !errors.Is(err, errInflateTooLarge) {
		t.Fatalf("the limit must cover all parts together: %v", err)
	}
	// Bytes after a final block that are not a block are an error, not ignored.
	m = &messageInflater{max: maxWSFrame}
	if _, got, _, _, err := m.next(true, 1, append(wire.Bytes(), 0xff, 0xff), true); !errors.Is(err, errDeflateProtocol) {
		t.Fatalf("trailing garbage: %q, %v", got, err)
	}
}

func TestInflaterLimitsAndProtocolErrors(t *testing.T) {
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, 9)
	_, _ = w.Write(make([]byte, 100_000))
	_ = w.Flush()
	bomb := bytes.TrimSuffix(buf.Bytes(), deflateTail)

	m := &messageInflater{max: 99_999}
	if _, _, _, _, err := m.next(true, 1, bomb, true); !errors.Is(err, errInflateTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	m = &messageInflater{max: 100_000}
	if _, got, _, _, err := m.next(true, 1, bomb, true); err != nil || len(got) != 100_000 {
		t.Fatalf("at the limit: %d bytes, %v", len(got), err)
	}
	if _, _, _, _, err := m.next(true, 1, []byte{0xff, 0xff, 0xff}, true); !errors.Is(err, errDeflateProtocol) {
		t.Fatalf("garbage: %v", err)
	}
	m = &messageInflater{max: 10}
	_, _, _, _, _ = m.next(true, 1, make([]byte, 8), false)
	if _, _, _, _, err := m.next(false, 0, make([]byte, 8), false); !errors.Is(err, errInflateTooLarge) {
		t.Fatalf("pending over the limit: %v", err)
	}
	m = &messageInflater{max: 10}
	if _, _, _, _, err := m.next(true, 0, nil, true); !errors.Is(err, errDeflateProtocol) {
		t.Fatalf("RSV1 on a continuation: %v", err)
	}
}

// startCDPProxy runs the real handler in front of an upstream that echoes, and
// splits any message holding "split-reply" over three frames. "leave" makes it
// hang up.
func startCDPProxy(t *testing.T, restricted bool) string {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Sec-WebSocket-Extensions"); got != "" {
			t.Errorf("extension offered to Chromium: %q", got)
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", websocketAccept(r.Header.Get("Sec-WebSocket-Key")))
		_ = rw.Flush()
		var mu sync.Mutex
		for {
			fin, opcode, payload, err := readFrame(rw.Reader)
			if err != nil || opcode == 0x8 || string(payload) == "leave" {
				return
			}
			if strings.Contains(string(payload), "split-reply") {
				third := len(payload) / 3
				_ = writeFrameToConn(conn, &mu, 1, payload[:third], false, false)
				_ = writeFrameToConn(conn, &mu, 0, payload[third:2*third], false, false)
				_ = writeFrameToConn(conn, &mu, 0, payload[2*third:], false, true)
				continue
			}
			_ = writeFrameToConn(conn, &mu, opcode, payload, false, fin)
		}
	}))
	t.Cleanup(upstream.Close)
	proxy := httptest.NewServer(cdpMux(strings.TrimPrefix(upstream.URL, "http://"), restricted, readyGate{}))
	t.Cleanup(proxy.Close)
	return strings.TrimPrefix(proxy.URL, "http://")
}

// What the gateway adds to a request on /cdp-internal.
const gatewayPrefix = "/cdp-internal/session/token"

// openCDP upgrades and returns the raw response head with the connection.
func openCDP(t *testing.T, addr, offer, prefix string) (string, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if offer != "" {
		offer = "Sec-WebSocket-Extensions: " + offer + "\r\n"
	}
	if prefix != "" {
		offer += "X-Forwarded-Prefix: " + prefix + "\r\n"
	}
	fmt.Fprintf(conn, "GET /devtools/browser/x HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n%s\r\n", offer)
	reader := bufio.NewReader(conn)
	head := ""
	for !strings.HasSuffix(head, "\r\n\r\n") {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		head += line
	}
	return head, conn, reader
}

// With the switch off, on the restricted port, or with no offer, the bytes are
// the ones the proxy sent before it knew about compression.
func TestCDPWithoutCompressionIsByteIdentical(t *testing.T) {
	const plainHead = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"
	for _, tc := range []struct {
		name, flag, offer, prefix string
		restricted                bool
	}{
		{"off by default", "", "permessage-deflate", gatewayPrefix, false},
		{"switched off", "false", "permessage-deflate", gatewayPrefix, false},
		{"restricted port", "true", "permessage-deflate", gatewayPrefix, true},
		{"no offer", "true", "", gatewayPrefix, false},
		{"offer it cannot honour", "true", "permessage-deflate; server_max_window_bits=9", gatewayPrefix, false},
		{"same-pod client", "true", "permessage-deflate", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CDP_WS_COMPRESSION", tc.flag)
			head, conn, reader := openCDP(t, startCDPProxy(t, tc.restricted), tc.offer, tc.prefix)
			if head != plainHead {
				t.Fatalf("handshake changed: %q", head)
			}
			message := `{"id":1,"method":"Browser.getVersion","pad":"` + strings.Repeat("a", 200) + `"}`
			_ = writeFrameToConn(conn, &sync.Mutex{}, 1, []byte(message), true, true)
			want := append([]byte{0x81, 126, 0, byte(len(message))}, message...)
			got := make([]byte, len(want))
			if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("frame changed: %q, %v", got, err)
			}
		})
	}
}

func TestCDPCompressionEndToEnd(t *testing.T) {
	for _, shim := range []string{"false", "true"} {
		for _, offer := range []string{"permessage-deflate", "permessage-deflate; server_no_context_takeover"} {
			t.Run("shim="+shim+" "+offer, func(t *testing.T) {
				t.Setenv("CDP_WS_COMPRESSION", "true")
				t.Setenv("CDP_RUNTIME_SHIM", shim)
				head, conn, reader := openCDP(t, startCDPProxy(t, false), offer, gatewayPrefix)
				if !strings.Contains(head, "Sec-WebSocket-Extensions: permessage-deflate") {
					t.Fatalf("not negotiated: %q", head)
				}
				var mu sync.Mutex
				pad := strings.Repeat("the same words again ", 30)

				// One decoder for the whole connection, as a client with context
				// takeover has; per message when takeover is off.
				var history []byte
				receive := func() string {
					t.Helper()
					var wire []byte
					compressed := false
					for first := true; ; first = false {
						bits, err := reader.Peek(1)
						if err != nil {
							t.Fatal(err)
						}
						rsv1 := bits[0]&0x40 != 0
						if first {
							compressed = rsv1
						} else if rsv1 {
							t.Fatal("RSV1 on a continuation frame")
						}
						fin, _, payload, err := readFrame(reader)
						if err != nil {
							t.Fatal(err)
						}
						wire = append(wire, payload...)
						if fin {
							break
						}
					}
					if !compressed {
						return string(wire)
					}
					dict := history
					if strings.Contains(offer, "server_no_context") {
						dict = nil
					}
					out, err := io.ReadAll(flate.NewReaderDict(io.MultiReader(bytes.NewReader(wire), bytes.NewReader(inflateTail)), dict))
					if err != nil {
						t.Fatal(err)
					}
					history = append(history, out...)
					history = history[max(0, len(history)-32768):]
					return string(out)
				}
				send := func(message string, frames int) {
					t.Helper()
					var buf bytes.Buffer
					w, _ := flate.NewWriter(&buf, 6)
					_, _ = w.Write([]byte(message))
					_ = w.Flush()
					wire := bytes.TrimSuffix(buf.Bytes(), deflateTail)
					for i := range frames {
						opcode := byte(0)
						if i == 0 {
							opcode = 1
						}
						piece := wire[i*len(wire)/frames : (i+1)*len(wire)/frames]
						mu.Lock()
						err := writeFrameLocked(conn, opcode, piece, true, i == frames-1, i == 0)
						mu.Unlock()
						if err != nil {
							t.Fatal(err)
						}
						if i == 0 && frames > 1 { // a ping may sit inside a message
							_ = writeFrameToConn(conn, &mu, 0x9, []byte("ping"), true, true)
							if _, op, b, err := readFrame(reader); err != nil || op != 0xA || string(b) != "ping" {
								t.Fatalf("pong: %d %q %v", op, b, err)
							}
						}
					}
				}
				for i := range 40 {
					message := fmt.Sprintf(`{"id":%d,"method":"Page.x","pad":"%s"}`, i, pad)
					switch i % 4 {
					case 1:
						message = fmt.Sprintf(`{"id":%d,"x":"split-reply %s"}`, i, pad)
					case 2:
						message = fmt.Sprintf(`{"id":%d}`, i)
					case 3:
						message = fmt.Sprintf(`{"id":%d,"pad":"%s"}`, i, strings.Repeat(pad, 500))
					}
					send(message, 1+i%3)
					if got := receive(); got != message {
						t.Fatalf("message %d came back as %.80q", i, got)
					}
				}
				// An uncompressed message is still allowed on the connection.
				_ = writeFrameToConn(conn, &mu, 1, []byte(`{"id":99}`), true, true)
				if got := receive(); got != `{"id":99}` {
					t.Fatalf("plain message came back as %q", got)
				}
			})
		}
	}
}

func TestLargeCompressedBufferIsReleased(t *testing.T) {
	var out bytes.Buffer
	b := &cdpBridge{client: &nopConn{w: &out}, deflate: &messageDeflater{takeover: true}}
	random := make([]byte, 3*deflateKeepBuffer)
	_, _ = rand.Read(random)
	if err := b.writeClient(2, random, true); err != nil {
		t.Fatal(err)
	}
	if got := b.deflate.buf.Cap(); got > deflateKeepBuffer {
		t.Fatalf("still holding %d bytes", got)
	}
	_, _, payload, err := readFrame(bufio.NewReader(&out))
	if err != nil {
		t.Fatal(err)
	}
	_, got, _, _, err := (&messageInflater{max: maxWSFrame}).next(true, 2, payload, true)
	if err != nil || !bytes.Equal(got, random) {
		t.Fatalf("large message damaged: %d bytes, %v", len(got), err)
	}
}

// The shim writes to the client from several goroutines. With takeover, the
// order on the wire has to be the order of compression.
func TestConcurrentCompressedWritesStayDecodable(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	b := &cdpBridge{client: client, deflate: &messageDeflater{takeover: true}}
	const writers, each = 8, 50
	for w := range writers {
		go func() {
			for i := range each {
				_ = b.writeClient(1, []byte(fmt.Sprintf(`{"writer":%d,"i":%d,"pad":"%s"}`, w, i, strings.Repeat("z", 80))), true)
			}
		}()
	}
	_ = peer.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(peer)
	var history []byte
	for range writers * each {
		_, _, payload, err := readFrame(reader)
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(flate.NewReaderDict(io.MultiReader(bytes.NewReader(payload), bytes.NewReader(inflateTail)), history))
		if err != nil || !bytes.HasSuffix(out, []byte(`z"}`)) {
			t.Fatalf("undecodable: %q %v", out, err)
		}
		history = append(history, out...)
		history = history[max(0, len(history)-32768):]
	}
}

// Some clients, undici among them, refuse a message that inflates past 4 MiB
// but take the same message uncompressed.
func TestDeflaterLeavesVeryLargeMessagesUncompressed(t *testing.T) {
	d := &messageDeflater{takeover: true}
	for _, tc := range []struct {
		size int
		rsv1 bool
	}{
		{deflateMinSize - 1, false},
		{deflateMinSize, true},
		{4 << 20, true},
		{4<<20 + 1, false},
		{deflateMinSize, true}, // the shared window survives the skipped message
	} {
		payload := bytes.Repeat([]byte("a"), tc.size)
		out, rsv1, err := d.frame(0x1, payload, true)
		if err != nil || rsv1 != tc.rsv1 {
			t.Fatalf("size %d: rsv1=%v err=%v, want rsv1=%v", tc.size, rsv1, err, tc.rsv1)
		}
		if !rsv1 && !bytes.Equal(out, payload) {
			t.Fatalf("size %d: uncompressed payload was changed", tc.size)
		}
	}
	// The final size of a fragmented message is unknown when it starts.
	if _, rsv1, err := d.frame(0x1, bytes.Repeat([]byte("a"), 1024), false); err != nil || rsv1 {
		t.Fatalf("fragmented message: rsv1=%v err=%v, want it uncompressed", rsv1, err)
	}
}

func TestInflaterDropsTheLastMessage(t *testing.T) {
	payload := make([]byte, 16<<20)
	_, _ = rand.Read(payload)
	var packed bytes.Buffer
	w, _ := flate.NewWriter(&packed, flate.BestSpeed)
	_, _ = w.Write(payload)
	_ = w.Flush()
	heap := func() uint64 {
		var stats runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	for _, valid := range []bool{true, false} {
		m := &messageInflater{max: 64 << 20}
		before := heap()
		func() {
			in := append([]byte{}, bytes.TrimSuffix(packed.Bytes(), deflateTail)...)
			if !valid {
				in[0] = 0x07 // reserved block type
			}
			if _, _, _, _, err := m.next(true, 0x1, in, true); (err == nil) != valid {
				t.Fatalf("valid=%v: err=%v", valid, err)
			}
		}()
		if after := heap(); after > before+4<<20 {
			t.Errorf("valid=%v: idle inflater holds %d MiB", valid, (after-before)>>20)
		}
		runtime.KeepAlive(m)
	}
	runtime.KeepAlive(payload)
}

func TestCDPConnectionLog(t *testing.T) {
	message := strings.Repeat("the same words again ", 500)
	for _, tc := range []struct {
		name, compression, prefix, endedBy string
	}{
		{"compressed", "true", gatewayPrefix, "client"},
		{"flag off", "false", gatewayPrefix, "client"},
		{"browser leaves", "true", gatewayPrefix, "browser"},
		{"not through the gateway", "true", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CDP_WS_COMPRESSION", tc.compression)
			var logs syncBuffer
			log.SetOutput(&logs)
			defer log.SetOutput(os.Stderr)
			_, conn, reader := openCDP(t, startCDPProxy(t, false), "permessage-deflate", tc.prefix)
			var mu sync.Mutex
			_ = writeFrameToConn(conn, &mu, 1, []byte(message), true, true)
			if _, _, _, err := readFrame(reader); err != nil {
				t.Fatal(err)
			}
			if tc.endedBy == "browser" {
				_ = writeFrameToConn(conn, &mu, 1, []byte("leave"), true, true)
			} else {
				_ = conn.Close()
			}
			if tc.endedBy == "" {
				time.Sleep(100 * time.Millisecond)
				if got := logs.String(); strings.Contains(got, "[cdp]") {
					t.Fatalf("logged a connection from inside the pod: %q", got)
				}
				return
			}
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(logs.String(), "[cdp] close") && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			got := logs.String()
			compressed := tc.compression == "true"
			for _, want := range []string{
				fmt.Sprintf("[cdp] open compressed=%t", compressed),
				fmt.Sprintf("[cdp] close compressed=%t", compressed),
				"ended_by=" + tc.endedBy,
				fmt.Sprintf("sent=%d ", len(message)),
			} {
				if !strings.Contains(got, want) {
					t.Errorf("log lacks %q:\n%s", want, got)
				}
			}
			if same := strings.Contains(got, fmt.Sprintf("sent_wire=%d ", len(message))); same == compressed {
				t.Errorf("compressed=%t but the wire size says otherwise:\n%s", compressed, got)
			}
			if strings.Contains(got, tc.prefix) {
				t.Error("the log contains the session's access path")
			}
		})
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Empty final blocks add no output, so the size limit alone does not stop a
// message made of millions of them.
func TestInflaterLimitsFinalBlocks(t *testing.T) {
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, flate.BestSpeed)
	_, _ = w.Write(make([]byte, 40_000))
	_ = w.Close()
	message := func(blocks int) []byte {
		return append(append(append([]byte{}, buf.Bytes()...), bytes.Repeat([]byte{0x03, 0x00}, blocks)...), 0x00)
	}
	m := &messageInflater{max: maxWSFrame}
	if _, got, _, _, err := m.next(true, 1, message(100), true); err != nil || len(got) != 40_000 {
		t.Fatalf("a few final blocks: %d bytes, %v", len(got), err)
	}
	started := time.Now()
	if _, _, _, _, err := m.next(true, 1, message(4<<20), true); !errors.Is(err, errDeflateProtocol) {
		t.Fatalf("millions of final blocks: %v", err)
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("took %v to refuse", took)
	}
}

// A shim goroutine can outlive its connection by seconds; it must not keep the
// connection's compression state alive with it.
func TestCompressionStateIsDroppedOnClose(t *testing.T) {
	var out bytes.Buffer
	b := &cdpBridge{client: &nopConn{w: &out}, deflate: &messageDeflater{takeover: true}, inflate: &messageInflater{max: maxWSFrame}}
	b.dropCompression()
	if b.deflate != nil || b.inflate != nil {
		t.Fatal("compression state is still held")
	}
}

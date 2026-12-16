package main

import (
	"bytes"
	"compress/flate"
	"errors"
	"io"
	"net/http"
	"strings"
)

// permessage-deflate (RFC 7692) for the client side of the full CDP proxy. The
// proxy reads every CDP message, so compression ends here: the loopback hop to
// Chromium stays uncompressed.

const (
	// Below this a message is sent as it is; deflate would save next to nothing.
	deflateMinSize = 64
	// Above this a message is sent as it is: some clients, undici among them,
	// refuse one that inflates past 4 MiB but take it uncompressed.
	deflateMaxSize = 4 * 1024 * 1024
	// BestSpeed looks back only one message, so it misses most of what CDP
	// events repeat. Level 2 searches the whole window for about the same CPU;
	// higher levels cost more than they save.
	deflateLevel = 2
	// How far back a deflate block can refer.
	deflateWindow = 32 * 1024
	// How many final blocks one message may hold. Senders rarely use any; each
	// costs a window copy, even when it is empty.
	inflateMaxFinalBlocks = 1024
	// A buffer that grew past this for one large message is not kept.
	deflateKeepBuffer = 1024 * 1024
)

var (
	// Every sync flush ends with this; RFC 7692 leaves it off the wire.
	deflateTail = []byte{0x00, 0x00, 0xff, 0xff}
	// The tail put back, then an empty final block so the reader sees an end.
	inflateTail = append(append([]byte{}, deflateTail...), 0x01, 0x00, 0x00, 0xff, 0xff)

	errDeflateProtocol = errors.New("invalid compressed websocket message")
	errInflateTooLarge = errors.New("decompressed websocket message too large")
)

// negotiateDeflate picks the first permessage-deflate offer the proxy can
// honour. It returns the response header value, empty when there is none, and
// whether the window may carry over from one message to the next.
//
// The client is always told not to carry its own window over: commands are
// small, and it saves holding a window for them.
func negotiateDeflate(header http.Header) (response string, takeover bool) {
	offers := strings.Split(strings.Join(header.Values("Sec-WebSocket-Extensions"), ","), ",")
	for _, offer := range offers {
		if response, takeover, ok := acceptDeflateOffer(offer); ok {
			return response, takeover
		}
	}
	return "", false
}

func acceptDeflateOffer(offer string) (string, bool, bool) {
	parts := strings.Split(offer, ";")
	if !strings.EqualFold(strings.TrimSpace(parts[0]), "permessage-deflate") {
		return "", false, false
	}
	response, takeover := "permessage-deflate; client_no_context_takeover", true
	seen := map[string]bool{}
	for _, part := range parts[1:] {
		name, value, hasValue := strings.Cut(part, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.Trim(strings.TrimSpace(value), `"`)
		if seen[name] {
			return "", false, false
		}
		seen[name] = true
		switch name {
		case "server_no_context_takeover":
			if hasValue {
				return "", false, false
			}
			takeover = false
			response += "; server_no_context_takeover"
		case "client_no_context_takeover":
			if hasValue {
				return "", false, false
			}
		case "server_max_window_bits":
			// compress/flate always uses a 32 KiB window.
			if value != "15" {
				return "", false, false
			}
			response += "; server_max_window_bits=15"
		case "client_max_window_bits":
			// A hint; the reader handles every window size. A bad value still
			// makes the offer invalid.
			if hasValue && !validWindowBits(value) {
				return "", false, false
			}
		default:
			return "", false, false
		}
	}
	return response, takeover, true
}

func validWindowBits(value string) bool {
	switch value {
	case "8", "9", "10", "11", "12", "13", "14", "15":
		return true
	}
	return false
}

// messageDeflater compresses outgoing messages. With takeover, messages must
// reach the wire in the order they are compressed, so the caller holds the
// connection's write lock across both.
type messageDeflater struct {
	takeover bool
	buf      bytes.Buffer
	writer   *flate.Writer
}

// frame returns the payload to send for one data frame, and whether to set
// RSV1. The payload is valid until release or the next call.
//
// Only whole messages are compressed. A fragmented one does not say how large it
// will get, and Chromium does not send them.
func (d *messageDeflater) frame(opcode byte, payload []byte, fin bool) ([]byte, bool, error) {
	if opcode == 0x0 || !fin || len(payload) < deflateMinSize || len(payload) > deflateMaxSize {
		return payload, false, nil
	}
	d.buf.Reset()
	if d.writer == nil {
		writer, err := flate.NewWriter(&d.buf, deflateLevel)
		if err != nil {
			return nil, false, err
		}
		d.writer = writer
	} else if !d.takeover {
		d.writer.Reset(&d.buf)
	}
	if _, err := d.writer.Write(payload); err != nil {
		return nil, false, err
	}
	if err := d.writer.Flush(); err != nil {
		return nil, false, err
	}
	return bytes.TrimSuffix(d.buf.Bytes(), deflateTail), true, nil
}

// release lets go of a large buffer once its frame is sent, so that a quiet
// connection does not hold on to its last big response.
func (d *messageDeflater) release() {
	if d.buf.Cap() > deflateKeepBuffer {
		d.buf = bytes.Buffer{}
	}
}

// messageInflater restores incoming messages. A compressed message comes back
// whole, as one final frame; anything else comes back as it went in.
type messageInflater struct {
	max     uint64
	open    bool
	opcode  byte
	pending []byte
	reader  io.ReadCloser
}

// next takes one data frame and returns the frame to handle now, or held while
// a compressed message is still incomplete.
func (m *messageInflater) next(rsv1 bool, opcode byte, payload []byte, fin bool) (byte, []byte, bool, bool, error) {
	switch {
	case opcode == 0x0 && rsv1, opcode != 0x0 && m.open:
		return opcode, nil, fin, false, errDeflateProtocol
	case opcode == 0x0 && !m.open, opcode != 0x0 && !rsv1:
		return opcode, payload, fin, false, nil
	case opcode != 0x0:
		m.open, m.opcode, m.pending = true, opcode, payload
	default:
		if uint64(len(m.pending))+uint64(len(payload)) > m.max {
			return opcode, nil, fin, false, errInflateTooLarge
		}
		m.pending = append(m.pending, payload...)
	}
	if !fin {
		return opcode, nil, fin, true, nil
	}
	whole, err := m.inflate(m.pending)
	m.open, m.pending = false, nil
	return m.opcode, whole, true, false, err
}

func (m *messageInflater) inflate(compressed []byte) ([]byte, error) {
	// The reader is kept for the next message; do not let it keep this one.
	defer func() {
		if m.reader != nil {
			_ = m.reader.(flate.Resetter).Reset(bytes.NewReader(nil), nil)
		}
	}()
	// A bytes.Reader is read a byte at a time, never ahead, so what is left in
	// it after a final block is exactly what the sender put after that block.
	source := bytes.NewReader(append(compressed, inflateTail...))
	var whole bytes.Buffer
	for range inflateMaxFinalBlocks {
		window := whole.Bytes()
		window = window[max(0, len(window)-deflateWindow):]
		if m.reader == nil {
			m.reader = flate.NewReaderDict(source, window)
		} else if err := m.reader.(flate.Resetter).Reset(source, window); err != nil {
			return nil, err
		}
		// One byte past the limit tells "exactly at it" from "over it".
		room := int64(m.max) + 1 - int64(whole.Len())
		if _, err := whole.ReadFrom(io.LimitReader(m.reader, room)); err != nil {
			return nil, errDeflateProtocol
		}
		if uint64(whole.Len()) > m.max {
			return nil, errInflateTooLarge
		}
		// A sender may end a block as final and carry on with another one.
		if source.Len() <= len(inflateTail) {
			return whole.Bytes(), nil
		}
	}
	return nil, errDeflateProtocol
}

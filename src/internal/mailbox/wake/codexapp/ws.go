package codexapp

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const maxFrame = 1 << 20

// wsConn is a minimal client-side WebSocket over a unix socket: text frames
// out (masked), text/ping/close frames in. Stdlib only.
type wsConn struct {
	c net.Conn
	r *bufio.Reader
}

func dialWS(sockPath string, deadline time.Time) (*wsConn, error) {
	c, err := net.DialTimeout("unix", sockPath, time.Until(deadline))
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(deadline)
	w := &wsConn{c: c, r: bufio.NewReader(c)}
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		c.Close()
		return nil, err
	}
	req := "GET /rpc HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\n\r\n"
	if _, err := c.Write([]byte(req)); err != nil {
		c.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(w.r, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return nil, fmt.Errorf("codexapp: upgrade refused: %s", resp.Status)
	}
	return w, nil
}

func (w *wsConn) close() { _ = w.c.Close() }

func (w *wsConn) writeFrame(opcode byte, data []byte) error {
	hdr := []byte{0x80 | opcode}
	n := len(data)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n < 65536:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}
	out := append(hdr, mask...)
	for i, b := range data {
		out = append(out, b^mask[i%4])
	}
	_, err := w.c.Write(out)
	return err
}

func (w *wsConn) writeText(data []byte) error { return w.writeFrame(0x1, data) }

// readMessage returns the next complete text message, answering pings and
// failing on close or EOF.
func (w *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0F
		n := uint64(h[1] & 0x7F)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > maxFrame {
			return nil, fmt.Errorf("codexapp: frame too large: %d", n)
		}
		var mask [4]byte
		masked := h[1]&0x80 != 0
		if masked {
			if _, err := io.ReadFull(w.r, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(w.r, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, errors.New("codexapp: server closed connection")
		case 0x9:
			if err := w.writeFrame(0xA, payload); err != nil {
				return nil, err
			}
		case 0xA:
		default:
			if len(msg)+len(payload) > maxFrame {
				return nil, fmt.Errorf("codexapp: message too large: %d bytes (cap %d)", len(msg)+len(payload), maxFrame)
			}
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		}
	}
}

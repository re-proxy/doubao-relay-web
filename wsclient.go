package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A minimal RFC 6455 client. Chrome's DevTools Protocol speaks WebSocket, and
// pulling in a dependency just to import cookies would break the "single static
// binary" deployment promise, so the parts of the protocol CDP needs live here:
// text frames, fragmentation-free payloads, and ping/pong keepalive.

const (
	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	// CDP payloads are small JSON documents; this only guards against a runaway
	// frame turning into an unbounded allocation.
	wsMaxPayload = 32 << 20
)

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader

	wmu sync.Mutex
}

// wsDial performs the HTTP upgrade handshake and returns a ready connection.
func wsDial(ctx context.Context, rawURL string) (*wsConn, error) {
	u, e := url.Parse(rawURL)
	if e != nil {
		return nil, fmt.Errorf("无效的 WebSocket 地址: %w", e)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, fmt.Errorf("不支持的 WebSocket 协议: %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, e := dialer.DialContext(ctx, "tcp", host)
	if e != nil {
		return nil, fmt.Errorf("无法连接调试端口: %w", e)
	}
	if u.Scheme == "wss" {
		tlsConn, ok := conn.(interface{ HandshakeContext(context.Context) error })
		if !ok {
			conn.Close()
			return nil, errors.New("wss 需要 TLS 连接")
		}
		if e = tlsConn.HandshakeContext(ctx); e != nil {
			conn.Close()
			return nil, e
		}
	}

	keyBytes := make([]byte, 16)
	if _, e = rand.Read(keyBytes); e != nil {
		conn.Close()
		return nil, e
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, e = io.WriteString(conn, req); e != nil {
		conn.Close()
		return nil, e
	}

	br := bufio.NewReaderSize(conn, 32*1024)
	status, e := readHTTPResponseHead(br)
	if e != nil {
		conn.Close()
		return nil, e
	}
	if status != 101 {
		conn.Close()
		return nil, fmt.Errorf("调试端口拒绝升级 WebSocket: HTTP %d", status)
	}
	// Keep one deadline for the handshake only; CDP traffic manages its own.
	_ = conn.SetReadDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

// readHTTPResponseHead consumes the status line and headers, returning the code.
func readHTTPResponseHead(br *bufio.Reader) (int, error) {
	line, e := br.ReadString('\n')
	if e != nil {
		return 0, e
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, errors.New("调试端口返回了无法解析的响应")
	}
	var status int
	if _, e = fmt.Sscanf(fields[1], "%d", &status); e != nil {
		return 0, errors.New("调试端口返回了无法解析的状态码")
	}
	for {
		h, e := br.ReadString('\n')
		if e != nil {
			return 0, e
		}
		if h == "\r\n" || h == "\n" {
			return status, nil
		}
	}
}

func (c *wsConn) Close() error { return c.conn.Close() }

// WriteText sends one masked text frame, as a client must.
func (c *wsConn) WriteText(payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.writeFrame(wsOpText, payload)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	var header [14]byte
	header[0] = 0x80 | opcode
	n := len(payload)
	pos := 2
	switch {
	case n < 126:
		header[1] = byte(n)
	case n <= 0xFFFF:
		header[1] = 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		pos = 4
	default:
		header[1] = 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		pos = 10
	}
	header[1] |= 0x80 // mask bit
	var mask [4]byte
	if _, e := rand.Read(mask[:]); e != nil {
		return e
	}
	copy(header[pos:], mask[:])
	if _, e := c.conn.Write(header[:pos+4]); e != nil {
		return e
	}
	// Mask into a fresh buffer: the caller's slice must not be mutated.
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	_, e := c.conn.Write(masked)
	return e
}

// ReadMessage returns the next complete text or binary message, answering pings
// transparently. Fragmented messages are reassembled.
func (c *wsConn) ReadMessage(ctx context.Context) ([]byte, error) {
	var assembled []byte
	fin := false
	for !fin {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		opcode, payload, last, e := c.readFrame()
		if e != nil {
			return nil, e
		}
		fin = last
		switch opcode {
		case wsOpPing:
			c.wmu.Lock()
			_ = c.writeFrame(wsOpPong, payload)
			c.wmu.Unlock()
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			return nil, io.EOF
		case wsOpText, wsOpBinary, wsOpContinuation:
			assembled = append(assembled, payload...)
			if len(assembled) > wsMaxPayload {
				return nil, errors.New("WebSocket 消息过大")
			}
		default:
			// Reserved control frames are ignored rather than fatal.
			continue
		}
	}
	return assembled, nil
}

func (c *wsConn) readFrame() (opcode byte, payload []byte, fin bool, err error) {
	var head [2]byte
	if _, err = io.ReadFull(c.br, head[:]); err != nil {
		return 0, nil, false, err
	}
	fin = head[0]&0x80 != 0
	opcode = head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := int(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, false, err
		}
		length = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, false, err
		}
		length = int(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > wsMaxPayload {
		return 0, nil, false, errors.New("WebSocket 帧长度非法")
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return 0, nil, false, err
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return 0, nil, false, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, fin, nil
}

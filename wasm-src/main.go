// main.go - Browser-side VLESS proxy (pure stdlib, no xray-core dependency)
package main

import (
	_ "embed"
	"bufio"
	"errors"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall/js"
	"time"
)

//go:embed cacert.pem
var caCertPEM []byte

var (
	rootCAOnce sync.Once
	rootCAPool *x509.CertPool
)

func rootCAs() *x509.CertPool {
	rootCAOnce.Do(func() {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCertPEM) {
			jsLog("WARN: no CA certs parsed")
			return
		}
		rootCAPool = pool
		jsLog("root CAs loaded (%d bytes)", len(caCertPEM))
	})
	return rootCAPool
}

type nodeConfig struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	UUID    string `json:"uuid"`
	WsPath  string `json:"wsPath"`
	SNI     string `json:"sni"`
}

var (
	stateMu   sync.Mutex
	cfg       nodeConfig
	bytesUp   int64
	bytesDown int64
	connected bool
)

func addUp(n int64)   { stateMu.Lock(); bytesUp += n; stateMu.Unlock() }
func addDown(n int64) { stateMu.Lock(); bytesDown += n; stateMu.Unlock() }

// ─── WebSocket bridge ────────────────────────────────────────────────────────

type wsConn struct {
	ws      js.Value
	readCh  chan []byte
	closeCh chan struct{}
	readBuf []byte
	writeMu sync.Mutex
}

func newWSConn(ws js.Value) *wsConn {
	c := &wsConn{ws: ws, readCh: make(chan []byte, 64), closeCh: make(chan struct{})}
	ws.Set("binaryType", "arraybuffer")
	ws.Call("addEventListener", "message", js.FuncOf(func(this js.Value, args []js.Value) any {
		data := args[0].Get("data")
		if data.InstanceOf(js.Global().Get("ArrayBuffer")) {
			buf := js.Global().Get("Uint8Array").New(data)
			b := make([]byte, buf.Length())
			js.CopyBytesToGo(b, buf)
			select {
			case c.readCh <- b:
			default:
				select {
				case <-c.readCh:
				default:
				}
				c.readCh <- b
			}
		}
		return nil
	}))
	onClose := js.FuncOf(func(this js.Value, args []js.Value) any {
		select {
		case <-c.closeCh:
		default:
			close(c.closeCh)
		}
		return nil
	})
	ws.Call("addEventListener", "close", onClose)
	ws.Call("addEventListener", "error", onClose)
	return c
}

func (c *wsConn) Read(p []byte) (int, error) {
	for len(c.readBuf) == 0 {
		select {
		case frame, ok := <-c.readCh:
			if !ok {
				return 0, io.EOF
			}
			c.readBuf = frame
		case <-c.closeCh:
			select {
			case frame := <-c.readCh:
				c.readBuf = frame
			default:
				return 0, io.EOF
			}
		}
	}
	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	return n, nil
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.closeCh:
		return 0, net.ErrClosed
	default:
	}
	buf := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(buf, p)
	c.ws.Call("send", buf)
	ba := func() int {
		defer func() { recover() }() // ws 关闭后属性访问可能异常
		v := c.ws.Get("bufferedAmount")
		if v.IsUndefined() {
			return -1
		}
		return v.Int()
	}
	for i := 0; i < 3000; i++ {
		select {
		case <-c.closeCh:
			return len(p), nil
		default:
		}
		if ba() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return len(p), nil
}

func (c *wsConn) Close() error {
	select {
	case <-c.closeCh:
	default:
		close(c.closeCh)
	}
	func() { defer func() { recover() }(); c.ws.Call("close") }()
	return nil
}
func (c *wsConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (c *wsConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (c *wsConn) SetDeadline(t time.Time) error      { return nil }
func (c *wsConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *wsConn) SetWriteDeadline(t time.Time) error { return nil }

func openWS(cfg nodeConfig) (*wsConn, error) {
	wsURL := fmt.Sprintf("wss://%s:%d%s", cfg.SNI, cfg.Port, cfg.WsPath)
	ws := js.Global().Get("WebSocket").New(wsURL)
	// ★ 立即创建 wsConn 并注册全部 listener：
	// 若等到 open 事件再注册 message listener，握手后立即到达的帧会丢失。
	conn := newWSConn(ws)
	opened := make(chan struct{})
	failed := make(chan struct{}, 1)
	h1 := js.FuncOf(func(this js.Value, args []js.Value) any {
		select {
		case <-opened:
		default:
			close(opened)
		}
		return nil
	})
	h2 := js.FuncOf(func(this js.Value, args []js.Value) any {
		select {
		case failed <- struct{}{}:
		default:
		}
		return nil
	})
	ws.Call("addEventListener", "open", h1)
	ws.Call("addEventListener", "error", h2)
	defer func() { h1.Release(); h2.Release() }()
	select {
	case <-opened:
		return conn, nil
	case <-failed:
		func() { defer func() { recover() }(); ws.Call("close") }()
		return nil, fmt.Errorf("ws failed (%s)", wsURL)
	case <-time.After(20 * time.Second):
		func() { defer func() { recover() }(); ws.Call("close") }()
		return nil, fmt.Errorf("ws timeout (%s)", wsURL)
	}
}

// ─── VLESS protocol ──────────────────────────────────────────────────────────

const (
	vlessVer       byte = 0
	vlessCmdTCP    byte = 1
	addrTypeIPv4   byte = 1
	addrTypeDomain byte = 2
	addrTypeIPv6   byte = 3
)

func encodeHeader(uuidHex string, cmd byte, addrType byte, addr []byte, port uint16) []byte {
	// 兼容带横杠的标准 UUID 格式：去掉横杠
	uuidHex = strings.ReplaceAll(uuidHex, "-", "")
	if len(uuidHex) != 32 {
		panic("bad uuid: " + uuidHex)
	}
	uuid := make([]byte, 16)
	for i := 0; i < 16; i++ {
		var v byte
		for j := 0; j < 2; j++ {
			c := uuidHex[i*2+j]
			switch {
			case c >= '0' && c <= '9':
				v = v<<4 | (c - '0')
			case c >= 'a' && c <= 'f':
				v = v<<4 | (c - 'a' + 10)
			case c >= 'A' && c <= 'F':
				v = v<<4 | (c - 'A' + 10)
			}
		}
		uuid[i] = v
	}
	body := make([]byte, 0, 1+16+1+1+2+1+len(addr)+2)
	body = append(body, vlessVer)
	body = append(body, uuid...)
	body = append(body, 0) // addonsLen=0
	body = append(body, cmd)
	body = append(body, byte(port>>8), byte(port&0xff))
	body = append(body, addrType)
	body = append(body, byte(len(addr)))
	body = append(body, addr...)
	return body
}

func encodeAddress(s string) (byte, []byte) {
	if ip := net.ParseIP(s); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return addrTypeIPv4, ip4.To4()
		}
		return addrTypeIPv6, ip.To16()
	}
	return addrTypeDomain, []byte(s)
}

func readExact(r io.Reader, n int) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func doVLESSRequest(conn net.Conn, req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	port := uint16(443)
	if p := req.URL.Port(); p != "" {
		var err error
		port, err = uint16FromString(p)
		if err != nil {
			return nil, err
		}
	}
	addrType, addrBytes := encodeAddress(host)

	httpBuf := new(bytes.Buffer)
	req.Write(httpBuf)
	httpBody := httpBuf.Bytes()

	header := encodeHeader(cfg.UUID, vlessCmdTCP, addrType, addrBytes, port)

	data := make([]byte, 0, len(header)+len(httpBody))
	data = append(data, header...)
	data = append(data, httpBody...)
	if _, err := conn.Write(data); err != nil {
		return nil, err
	}
	addUp(int64(len(data)))

	// VLESS 响应头: ver(1B) | addonsLen(1B) | addons(N)；其后全是裸数据流（无长度前缀）
	hdr, err := readExact(conn, 2)
	if err != nil {
		return nil, fmt.Errorf("vless resp header: %w", err)
	}
	if hdr[0] != vlessVer {
		return nil, fmt.Errorf("vless bad version: %d", hdr[0])
	}
	if n := int(hdr[1]); n > 0 { // addonsLen
		addons, err := readExact(conn, n)
		if err != nil {
			return nil, fmt.Errorf("vless addons: %w", err)
		}
		_ = addons
	}

	// 流式读取全部响应直到连接关闭（Connection: close 由我们请求头声明）
	var respBody []byte
	buf := make([]byte, 16*1024)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			respBody = append(respBody, buf[:n]...)
			if len(respBody) > 24*1024*1024 {
				break // 上限保护
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if len(respBody) == 0 {
				return nil, fmt.Errorf("vless body: %w", err)
			}
			break // 已有数据，容忍读错误
		}
	}
	addDown(int64(len(respBody)))

	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(respBody)), req)
	if err != nil {
		return nil, fmt.Errorf("http parse: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(respBody))
	return resp, nil
}

func uint16FromString(s string) (uint16, error) {
	var n uint64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid port: %s", s)
		}
		n = n*10 + uint64(c-'0')
	}
	if n > 0xffff {
		return 0, fmt.Errorf("port out of range: %s", s)
	}
	return uint16(n), nil
}

// ─── 隧道传输层：http.Transport ↔ VLESS ─────────────────────────────────────

// vlessConn：把一条 WS 连接包装成目标站的 net.Conn。
// 写入时先发 VLESS 头（一次性），之后的数据作为裸 payload 流式追加。
type vlessConn struct {
	writeSeq    int
	respHdrDone bool
	ws          *wsConn
	dest     string // 已编码的 VLESS 头（首次 Write 时发送）
	header   []byte
	headerSent bool
	rBuf     []byte
	readMu   sync.Mutex
}

func newVlessConn(ws *wsConn, header []byte) *vlessConn {
	return &vlessConn{ws: ws, header: header}
}

func (v *vlessConn) ensureHeader(p []byte) error {
	if v.headerSent {
		return nil
	}
	v.headerSent = true
	// 首次写：头+首批数据同帧发出（规避 anti-probe）
	data := make([]byte, 0, len(v.header)+len(p))
	data = append(data, v.header...)
	data = append(data, p...)
	jsLog("first frame: header %dB + payload %dB (total %d)", len(v.header), len(p), len(data))
	_, err := v.ws.Write(data)
	return err
}

func (v *vlessConn) Read(p []byte) (int, error) {
	// 首次读：剥离 VLESS 响应头 ver(1B)+addonsLen(1B)+addons(N)，只把 payload 给上层
	if !v.respHdrDone {
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(v.ws, hdr); err != nil {
			jsLog("resp header read: %v", err)
			return 0, err
		}
		if hdr[0] != vlessVer {
			jsLog("bad resp ver: %d", hdr[0])
			return 0, fmt.Errorf("vless bad response version: %d", hdr[0])
		}
		if n := int(hdr[1]); n > 0 {
			addons := make([]byte, n)
			if _, err := io.ReadFull(v.ws, addons); err != nil {
				return 0, err
			}
		}
		v.respHdrDone = true
		jsLog("resp header stripped (ver=%d)", hdr[0])
	}
	n, err := v.ws.Read(p)
	if err != nil {
		jsLog("vlessConn read err after %dB: %v", n, err)
	}
	return n, err
}

func (v *vlessConn) Write(p []byte) (int, error) {
	v.writeSeq++
	jsLog("write #%d: %dB (headerSent=%v) first16=%x", v.writeSeq, len(p), v.headerSent, p[:minInt(16, len(p))])
	if !v.headerSent {
		if err := v.ensureHeader(p); err != nil {
			return 0, err
		}
		addUp(int64(len(p)))
		return len(p), nil
	}
	n, err := v.ws.Write(p)
	addUp(int64(n))
	return n, err
}

func minInt(a, b int) int { if a < b { return a }; return b }

func (v *vlessConn) Close() error                       { return v.ws.Close() }
func (v *vlessConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (v *vlessConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (v *vlessConn) SetDeadline(t time.Time) error      { return nil }
func (v *vlessConn) SetReadDeadline(t time.Time) error  { return nil }
func (v *vlessConn) SetWriteDeadline(t time.Time) error { return nil }

type tunnelTransport struct{}

func (t *tunnelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	port := uint16(80) // http 默认
	if req.URL.Scheme == "https" {
		port = 443
	}
	if p := req.URL.Port(); p != "" {
		var err error
		port, err = uint16FromString(p)
		if err != nil {
			return nil, err
		}
	}
	addrType, addrBytes := encodeAddress(host)
	header := encodeHeader(cfg.UUID, vlessCmdTCP, addrType, addrBytes, port)

	ws, err := openWS(cfg)
	if err != nil {
		return nil, err
	}
	conn := newVlessConn(ws, header)

	// https 目标：http.Transport 在此 conn 上自动做 TLS 握手（payload=ClientHello）
	rt := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return conn, nil
		},
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		TLSClientConfig: &tls.Config{
			RootCAs:    rootCAs(),
			ServerName: req.URL.Hostname(),
		},
	}
	return rt.RoundTrip(req)
}

// ─── JS exports ──────────────────────────────────────────────────────────────

func jsLog(format string, args ...any) {
	js.Global().Get("console").Call("log", "[vless-go] "+fmt.Sprintf(format, args...))
}

func parseConfig(raw string) (nodeConfig, error) {
	var c nodeConfig
	// Use JS JSON.parse
	jsVal := js.Global().Get("JSON").Call("parse", js.ValueOf(raw))
	// Extract fields
	if v := jsVal.Get("address"); !v.IsUndefined() {
		c.Address = v.String()
	}
	if v := jsVal.Get("port"); !v.IsUndefined() {
		c.Port = v.Int()
	}
	if v := jsVal.Get("uuid"); !v.IsUndefined() {
		c.UUID = v.String()
	}
	if v := jsVal.Get("wsPath"); !v.IsUndefined() {
		c.WsPath = v.String()
	}
	if v := jsVal.Get("sni"); !v.IsUndefined() {
		c.SNI = v.String()
	}
	return c, nil
}

func xrayStart(this js.Value, args []js.Value) any {
	promise, resolve, reject := newPromise()
	if len(args) < 1 {
		reject(js.ValueOf("missing config"))
		return promise
	}
	raw := js.Global().Get("JSON").Call("stringify", args[0]).String()
	c, err := parseConfig(raw)
	if err != nil {
		reject(js.ValueOf("bad config: " + err.Error()))
		return promise
	}
	if c.Address == "" || c.UUID == "" {
		reject(js.ValueOf("address/uuid required"))
		return promise
	}
	if c.Port <= 0 {
		c.Port = 443
	}
	if c.SNI == "" {
		c.SNI = c.Address
	}
	if c.WsPath == "" {
		c.WsPath = "/"
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				jsLog("xrayStart PANIC: %v", r)
				reject(js.ValueOf(fmt.Sprintf("panic: %v", r)))
			}
		}()
		// 不预开 WS：空闲连接会触发服务端 anti-probe。
		// 只保存配置；真实拨号由每次 fetch 完成。
		stateMu.Lock()
		cfg = c
		connected = true
		stateMu.Unlock()
		jsLog("ready %s:%d ws=%s sni=%s", c.Address, c.Port, c.WsPath, c.SNI)
		resolve(js.ValueOf(map[string]any{"ok": true}))
	}()
	return promise
}

func xrayFetch(this js.Value, args []js.Value) any {
	promise, resolve, reject := newPromise()
	if len(args) < 1 {
		reject(js.ValueOf("missing url"))
		return promise
	}
	rawURL := args[0].String()
	stateMu.Lock()
	ok := connected
	stateMu.Unlock()
	if !ok {
		reject(js.ValueOf("not connected"))
		return promise
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				jsLog("xrayFetch PANIC: %v", r)
				reject(js.ValueOf(fmt.Sprintf("panic: %v", r)))
			}
		}()
		start := time.Now()
		reqCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, "GET", rawURL, nil)
		if err != nil {
			reject(js.ValueOf("bad url: " + err.Error()))
			return
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:130.0) Gecko/20100101 Firefox/130.0")
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

		client := &http.Client{
			Transport: &tunnelTransport{},
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return nil
			},
		}
		resp, err := client.Do(req)
		if err != nil {
			reject(js.ValueOf("fetch: " + err.Error()))
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 24*1024*1024))
		if err != nil {
			reject(js.ValueOf("read: " + err.Error()))
			return
		}

		hdrs := map[string]any{}
		for k, v := range resp.Header {
			if len(v) > 0 {
				hdrs[strings.ToLower(k)] = v[0]
			}
		}
		u8 := js.Global().Get("Uint8Array").New(len(body))
		js.CopyBytesToJS(u8, body)
		jsLog("%s -> %d %dB %dms", rawURL, resp.StatusCode, len(body), time.Since(start).Milliseconds())
		resolve(js.ValueOf(map[string]any{
			"status":  resp.StatusCode,
			"headers": hdrs,
			"body":    u8,
		}))
	}()
	return promise
}

func xrayStop(this js.Value, args []js.Value) any {
	stateMu.Lock()
	connected = false
	stateMu.Unlock()
	return js.ValueOf(map[string]any{"ok": true})
}

// ─── Promise helper ──────────────────────────────────────────────────────────

type promiseBox struct {
	set     chan struct{}
	resolve func(v any)
	reject  func(v any)
}

func newPromise() (js.Value, func(any), func(any)) {
	box := &promiseBox{set: make(chan struct{})}
	var fnRef js.Func
	fnRef = js.FuncOf(func(this js.Value, fnArgs []js.Value) any {
		box.resolve = func(v any) {
			defer func() { recover() }()
			if len(fnArgs) > 0 && !fnArgs[0].IsUndefined() {
				fnArgs[0].Invoke(toJSValue(v))
			}
		}
		box.reject = func(v any) {
			defer func() { recover() }()
			if len(fnArgs) > 1 && !fnArgs[1].IsUndefined() {
				fnArgs[1].Invoke(toJSValue(v))
			}
		}
		close(box.set)
		return nil
	})
	promise := js.Global().Get("Promise").New(fnRef)
	<-box.set
	return promise, box.resolve, box.reject
}

func toJSValue(v any) js.Value {
	switch t := v.(type) {
	case js.Value:
		return t
	case string:
		return js.ValueOf(t)
	default:
		return js.ValueOf(v)
	}
}

func main() {
	js.Global().Set("xrayStart", js.FuncOf(xrayStart))
	js.Global().Set("xrayFetch", js.FuncOf(xrayFetch))
	js.Global().Set("xrayStop", js.FuncOf(xrayStop))
	js.Global().Set("xrayStats", js.FuncOf(func(this js.Value, args []js.Value) any {
		stateMu.Lock()
		defer stateMu.Unlock()
		return js.ValueOf(map[string]any{"bytesUp": bytesUp, "bytesDown": bytesDown})
	}))
	jsLog("vless shim ready")
	// 主 goroutine 永不过期：select{} 在无其他 goroutine 时会触发
	// deadlock 检测导致 exit(2)，改用周期性 Sleep 让 runtime 认为有活干。
	for {
		time.Sleep(1 * time.Hour)
	}
}

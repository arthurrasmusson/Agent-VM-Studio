// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxGuestLineBytes = 128 << 20

// GuestError represents an error returned by or talking to vmfe-guest.
type GuestError struct {
	Message string
}

func (e *GuestError) Error() string { return e.Message }

// ExecEvent is one streamed stdout/stderr chunk from a guest command.
type ExecEvent struct {
	ID     int    `json:"id"`
	Event  any    `json:"event"`
	Stream string `json:"stream"`
	Data   string `json:"data"`
	B64    bool   `json:"b64"`
}

// RawBytes decodes the event payload bytes.
func (e ExecEvent) RawBytes() []byte {
	if e.B64 {
		if b, err := base64.StdEncoding.DecodeString(e.Data); err == nil {
			return b
		}
	}
	return []byte(e.Data)
}

// ExecOptions configures a vmfe-guest exec request.
type ExecOptions struct {
	Argv        []string
	Command     string
	Env         map[string]string
	Cwd         string
	TimeoutMS   int
	Stdin       string
	GUI         bool
	Detach      bool
	Stream      bool
	OnEvent     func(ExecEvent)
	SockTimeout time.Duration
}

// ExecResult contains the outcome of a vmfe-guest exec request.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	PID      int
	Exited   bool
	Raw      map[string]any
}

// GuestClient speaks NDJSON to vmfe-guest over a libvirt virtio-serial Unix socket.
// It is safe for concurrent use by multiple goroutines.
type GuestClient struct {
	SockPath string
	Timeout  time.Duration

	mu     sync.Mutex
	conn   net.Conn
	reader *bufio.Reader
	nextID int
}

// NewGuestClient creates a disconnected GuestClient for sockPath.
func NewGuestClient(sockPath string) *GuestClient {
	return &GuestClient{SockPath: sockPath, Timeout: 30 * time.Second}
}

// Connect dials the Unix socket (or TCP address when prefixed with "tcp://").
func (c *GuestClient) Connect(timeout time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectLocked(timeout)
}

func (c *GuestClient) connectLocked(timeout time.Duration) error {
	c.closeLocked()
	if timeout <= 0 {
		timeout = c.Timeout
	}
	network, addr := "unix", c.SockPath
	if strings.HasPrefix(c.SockPath, "tcp://") {
		network, addr = "tcp", strings.TrimPrefix(c.SockPath, "tcp://")
	}
	conn, err := net.DialTimeout(network, addr, timeout)
	if err != nil {
		return &GuestError{Message: fmt.Sprintf("connect guest agent %s: %v", c.SockPath, err)}
	}
	c.conn = conn
	c.reader = bufio.NewReaderSize(conn, 65536)
	return nil
}

// Close closes the underlying socket connection.
func (c *GuestClient) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

func (c *GuestClient) closeLocked() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
		c.reader = nil
	}
}

// Request sends one NDJSON command and waits for the matching reply, invoking onEvent for streamed events.
func (c *GuestClient) Request(cmd string, fields map[string]any, timeout time.Duration, onEvent func(ExecEvent)) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		if err := c.connectLocked(timeout); err != nil {
			return nil, err
		}
	}
	c.applyDeadlineLocked(timeout)
	c.nextID++
	rid := c.nextID
	payload := map[string]any{"id": rid, "cmd": cmd}
	for k, v := range fields {
		if v != nil {
			payload[k] = v
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if _, err := c.conn.Write(append(raw, '\n')); err != nil {
		c.closeLocked()
		return nil, &GuestError{Message: fmt.Sprintf("guest agent write error for %q: %v", cmd, err)}
	}
	return c.readReplyLocked(cmd, rid, timeout, onEvent)
}

func (c *GuestClient) applyDeadlineLocked(timeout time.Duration) {
	if timeout > 0 {
		_ = c.conn.SetDeadline(time.Now().Add(timeout))
	} else {
		_ = c.conn.SetDeadline(time.Time{})
	}
}

func (c *GuestClient) readReplyLocked(cmd string, rid int, timeout time.Duration, onEvent func(ExecEvent)) (map[string]any, error) {
	for {
		line, err := c.readLineLocked()
		if err != nil {
			c.closeLocked()
			return nil, classifyReadError(cmd, timeout, err)
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		msg, ok, err := handleGuestMessage(line, rid, onEvent)
		if err != nil || ok {
			return msg, err
		}
	}
}

func classifyReadError(cmd string, timeout time.Duration, err error) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &GuestError{Message: fmt.Sprintf("guest agent timed out after %s for %q", timeout, cmd)}
	}
	return &GuestError{Message: fmt.Sprintf("guest agent connection error for %q: %v", cmd, err)}
}

func (c *GuestClient) readLineLocked() (string, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := c.reader.ReadLine()
		if err != nil {
			return "", err
		}
		buf = append(buf, chunk...)
		if len(buf) > maxGuestLineBytes {
			return "", errors.New("guest agent response line too large")
		}
		if !isPrefix {
			return string(buf), nil
		}
	}
}

func handleGuestMessage(line string, rid int, onEvent func(ExecEvent)) (map[string]any, bool, error) {
	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return nil, false, nil
	}
	if intFromAny(msg["id"]) != rid {
		return nil, false, nil
	}
	if isEventField(msg["event"]) {
		if onEvent != nil {
			var ev ExecEvent
			_ = json.Unmarshal([]byte(line), &ev)
			onEvent(ev)
		}
		return nil, false, nil
	}
	if ok, _ := msg["ok"].(bool); ok {
		res, _ := msg["result"].(map[string]any)
		if res == nil {
			res = map[string]any{}
		}
		return res, true, nil
	}
	errMsg, _ := msg["error"].(string)
	return nil, true, &GuestError{Message: firstNonEmpty(errMsg, "guest command failed")}
}

// Ping checks agent liveness.
func (c *GuestClient) Ping(timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return c.Request("ping", nil, timeout, nil)
}

// Info retrieves guest OS, kernel, hostname, interfaces, and virtio-fs mounts.
func (c *GuestClient) Info(timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return c.Request("info", nil, timeout, nil)
}

// Exec runs a command inside the guest.
func (c *GuestClient) Exec(opts ExecOptions) (ExecResult, error) {
	fields := execFields(opts)
	sockTimeout := resolveExecSockTimeout(opts)
	res, err := c.Request("exec", fields, sockTimeout, opts.OnEvent)
	if err != nil {
		return ExecResult{}, err
	}
	return ExecResult{
		ExitCode: intFromAny(res["exit_code"]),
		Stdout:   strFromAny(res["stdout"]),
		Stderr:   strFromAny(res["stderr"]),
		PID:      intFromAny(res["pid"]),
		Exited:   boolFromAny(res["exited"]),
		Raw:      res,
	}, nil
}

func execFields(opts ExecOptions) map[string]any {
	fields := map[string]any{}
	if len(opts.Argv) > 0 {
		fields["argv"] = opts.Argv
	}
	if opts.Command != "" {
		fields["command"] = opts.Command
	}
	if len(opts.Env) > 0 {
		fields["env"] = opts.Env
	}
	if opts.Cwd != "" {
		fields["cwd"] = opts.Cwd
	}
	if opts.TimeoutMS > 0 {
		fields["timeout_ms"] = opts.TimeoutMS
	}
	if opts.Stdin != "" {
		fields["stdin"] = opts.Stdin
	}
	if opts.GUI {
		fields["gui"] = true
	}
	if opts.Detach {
		fields["detach"] = true
	}
	if opts.Stream {
		fields["stream"] = true
	}
	return fields
}

func resolveExecSockTimeout(opts ExecOptions) time.Duration {
	if opts.SockTimeout > 0 {
		return opts.SockTimeout
	}
	if opts.Detach {
		return 30 * time.Second
	}
	if opts.TimeoutMS > 0 {
		return time.Duration(opts.TimeoutMS)*time.Millisecond + 15*time.Second
	}
	if opts.GUI {
		return 0
	}
	return 300 * time.Second
}

// WaitPID polls or waits for a detached guest PID and returns its exit status.
func (c *GuestClient) WaitPID(pid, timeoutMS int) (ExecResult, error) {
	fields := map[string]any{"pid": pid}
	var sockTimeout time.Duration
	if timeoutMS > 0 {
		fields["timeout_ms"] = timeoutMS
		sockTimeout = time.Duration(timeoutMS)*time.Millisecond + 10*time.Second
	}
	res, err := c.Request("wait_pid", fields, sockTimeout, nil)
	if err != nil {
		return ExecResult{}, err
	}
	return ExecResult{
		ExitCode: intFromAny(res["exit_code"]),
		PID:      pid,
		Exited:   boolFromAny(res["exited"]),
		Raw:      res,
	}, nil
}

// KillPID terminates a detached guest PID (and its process group on Unix).
func (c *GuestClient) KillPID(pid int) error {
	_, err := c.Request("kill_pid", map[string]any{"pid": pid}, 15*time.Second, nil)
	return err
}

// MountShare mounts or unmounts a virtio-fs share inside the guest.
func (c *GuestClient) MountShare(tag, target string, unmount bool) (map[string]any, error) {
	fields := map[string]any{"tag": firstNonEmpty(tag, "vmfe"), "unmount": unmount}
	if target != "" {
		fields["target"] = target
	}
	return c.Request("mount_share", fields, 30*time.Second, nil)
}

// SetNetwork applies static/DHCP NIC settings inside the guest.
func (c *GuestClient) SetNetwork(nets []map[string]any) (map[string]any, error) {
	return c.Request("set_network", map[string]any{"nets": nets}, 30*time.Second, nil)
}

// WriteFile writes bytes (using base64 when non-UTF8) into the guest filesystem.
func (c *GuestClient) WriteFile(path string, data []byte, mode int) error {
	fields := map[string]any{"path": path}
	if utf8.Valid(data) {
		fields["data"] = string(data)
	} else {
		fields["data"] = base64.StdEncoding.EncodeToString(data)
		fields["b64"] = true
	}
	if mode > 0 {
		fields["mode"] = mode
	}
	_, err := c.Request("write_file", fields, 120*time.Second, nil)
	return err
}

// ReadFile reads a file from the guest filesystem.
func (c *GuestClient) ReadFile(path string) ([]byte, error) {
	res, err := c.Request("read_file", map[string]any{"path": path}, 60*time.Second, nil)
	if err != nil {
		return nil, err
	}
	data := strFromAny(res["data"])
	if boolFromAny(res["b64"]) {
		return base64.StdEncoding.DecodeString(data)
	}
	return []byte(data), nil
}

// Shutdown requests graceful guest shutdown or reboot.
func (c *GuestClient) Shutdown(reboot bool) error {
	cmd := "shutdown"
	if reboot {
		cmd = "reboot"
	}
	_, err := c.Request(cmd, nil, 15*time.Second, nil)
	return err
}

// WaitForAgent polls sockPath until vmfe-guest answers ping, ctx is cancelled, or timeout expires.
func WaitForAgent(ctx context.Context, sockPath string, timeout time.Duration, aliveFn func() bool) (*GuestClient, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if aliveFn != nil && !aliveFn() {
			return nil, fmt.Errorf("domain is not running while waiting for vmfe-guest")
		}
		client, err := tryConnectPing(sockPath)
		if err == nil {
			return client, nil
		}
		if err != errSocketAbsent {
			lastErr = err
		}
		if err := SleepContext(ctx, 500*time.Millisecond); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("vmfe-guest did not become ready within %s on %s: %v", timeout, sockPath, lastErr)
}

var errSocketAbsent = errors.New("socket absent")

func tryConnectPing(sockPath string) (*GuestClient, error) {
	if _, err := os.Stat(sockPath); err != nil {
		return nil, errSocketAbsent
	}
	client := NewGuestClient(sockPath)
	if err := client.Connect(2 * time.Second); err != nil {
		client.Close()
		return nil, err
	}
	if _, err := client.Ping(2 * time.Second); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	default:
		return 0
	}
}

func strFromAny(v any) string {
	s, _ := v.(string)
	return s
}

func boolFromAny(v any) bool {
	b, _ := v.(bool)
	return b
}

func isEventField(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	default:
		return false
	}
}

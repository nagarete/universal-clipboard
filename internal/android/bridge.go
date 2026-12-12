package android

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// server is the on-phone clipboard helper. Its source is in server/;
// rebuild it with make android-server.
//
//go:embed uclip-server.dex
var server []byte

const (
	serverMain = "dev.uclip.Server"
	serverPath = "/data/local/tmp/uclip-server.dex"
	origin     = "Android (ADB)"
	timeout    = 10 * time.Second
)

// Run waits for the paired phone, then syncs text with the local UClip
// daemon on port until the connection drops. Callers restart it.
func Run(ctx context.Context, p Pairing, port, limit int) error {
	f := finder{pairing: p, serials: map[string]string{}}
	var transport, link string
	for waiting := false; ; waiting = true {
		if transport, link = f.find(ctx); transport != "" {
			break
		}
		if !waiting {
			log.Print("android: waiting for the paired phone")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return session(ctx, transport, link, fmt.Sprintf("http://127.0.0.1:%d", port), limit)
}

type finder struct {
	pairing Pairing
	// adb transport -> hardware serial, so polling skips repeated getprop calls.
	serials     map[string]string
	lastConnect time.Time
}

// find returns the adb transport of the paired phone, preferring USB.
func (f *finder) find(ctx context.Context) (string, string) {
	list, err := devices(ctx)
	if err != nil {
		return "", ""
	}
	var wifi string
	for _, d := range list {
		if d.state != "device" {
			continue
		}
		serial, ok := f.serials[d.transport]
		if !ok {
			serial, err = shell(ctx, d.transport, "getprop ro.serialno")
			if err != nil {
				continue
			}
			f.serials[d.transport] = serial
		}
		if serial != f.pairing.Serial {
			continue
		}
		if !d.network() {
			return d.transport, "USB"
		}
		wifi = d.transport
	}
	if wifi != "" {
		return wifi, "Wi-Fi"
	}
	// Android 11+ wireless debugging reconnects through adb's mDNS on its own.
	// For adb tcpip, reconnect to the saved address at most every 15 seconds.
	if f.pairing.Address != "" && time.Since(f.lastConnect) > 15*time.Second {
		f.lastConnect = time.Now()
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = adb(cctx, "connect", f.pairing.Address)
		cancel()
		delete(f.serials, f.pairing.Address)
	}
	return "", ""
}

// session copies the helper to the phone, runs it as the adb shell user
// and syncs until either side stops.
func session(ctx context.Context, transport, link, url string, limit int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Replace the file by rename: a helper still running from a dropped
	// connection keeps its old copy mapped and would crash on an overwrite.
	push := exec.CommandContext(ctx, ADBPath(), "-s", transport, "shell", "-T", "cat > "+serverPath+".tmp && mv "+serverPath+".tmp "+serverPath)
	push.Stdin = bytes.NewReader(server)
	if out, err := push.CombinedOutput(); err != nil {
		return fmt.Errorf("copy helper to phone: %v %s", err, strings.TrimSpace(string(out)))
	}
	if xiaomi(ctx, transport) {
		if mode, _ := shell(ctx, transport, "appops get com.android.shell "+xiaomiClipboardOp); !strings.Contains(mode, "allow") {
			log.Print("android: this Xiaomi phone hides its copies from adb, so only computer-to-phone sync works. Rerun uclip setup --android to allow it")
		}
	}

	cmd := exec.CommandContext(ctx, ADBPath(), "-s", transport, "shell", "-T",
		fmt.Sprintf("CLASSPATH=%s app_process / %s %d", serverPath, serverMain, limit))
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { cancel(); _ = cmd.Wait() }()

	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		// Base64 grows text by a third; allow the payload limit plus headroom.
		sc.Buffer(make([]byte, 64<<10), limit*4/3+1024)
		for sc.Scan() {
			select {
			case lines <- strings.TrimRight(sc.Text(), "\r"):
			case <-ctx.Done():
				return
			}
		}
	}()

	select {
	case line, ok := <-lines:
		if !ok {
			return errors.New("phone helper exited during startup")
		}
		if line != "READY" {
			return fmt.Errorf("phone helper failed: %s", strings.TrimPrefix(line, "ERR "))
		}
	case <-time.After(20 * time.Second):
		return errors.New("phone helper did not start")
	}

	var mu sync.Mutex
	send := func(line string) error {
		mu.Lock()
		defer mu.Unlock()
		_, err := io.WriteString(stdin, line+"\n")
		return err
	}
	return syncText(ctx, send, lines, url, limit, link)
}

// The live stream sends a keepalive every 25 seconds. Bound individual
// reads so a stalled daemon cannot leave the bridge subscribed forever.
type daemonConn struct{ net.Conn }

func (c daemonConn) Read(p []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(45 * time.Second))
	return c.Conn.Read(p)
}

var daemon = &http.Client{
	Transport: &http.Transport{
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return daemonConn{conn}, nil
		},
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func desktopCopies(ctx context.Context, scanner *bufio.Scanner, limit int, out chan<- string) {
	defer close(out)
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var item struct{ Origin, Text string }
		if json.Unmarshal([]byte(line), &item) != nil {
			return
		}
		if item.Origin == origin || item.Text == "" || len(item.Text) > limit {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case out <- item.Text:
		}
	}
}

func push(ctx context.Context, url string, text []byte) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/android/push", bytes.NewReader(text))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain;charset=utf-8")
	resp, err := daemon.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("UClip rejected phone copy")
	}
	return nil
}

// syncText relays between the helper and the daemon. send writes one line
// to the helper; lines carries the helper's output.
func syncText(ctx context.Context, send func(string) error, lines <-chan string, url string, limit int, link string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/v1/android/stream", nil)
	if err != nil {
		return err
	}
	resp, err := daemon.Do(req)
	if err != nil {
		return errors.New("could not reach the local UClip daemon")
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 6*limit+4096) // JSON can escape a single byte as \uXXXX.
	if resp.StatusCode != 200 || !scanner.Scan() || scanner.Text() != ": connected" {
		return errors.New("local UClip daemon did not open a live clipboard stream")
	}
	copies := make(chan string)
	go desktopCopies(ctx, scanner, limit, copies)
	log.Printf("android: connected via %s, ready for copy and paste", link)

	// A Wi-Fi link can drop silently. Ping the helper and expect PONG.
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	var pending time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case text, ok := <-copies:
			if !ok {
				return errors.New("UClip stream closed")
			}
			if err := send("SET " + base64.StdEncoding.EncodeToString([]byte(text))); err != nil {
				return fmt.Errorf("write to phone: %w", err)
			}
		case <-ping.C:
			if !pending.IsZero() && time.Since(pending) > 15*time.Second {
				return errors.New("phone stopped responding")
			}
			if pending.IsZero() {
				pending = time.Now()
			}
			if err := send("PING"); err != nil {
				return fmt.Errorf("write to phone: %w", err)
			}
		case line, ok := <-lines:
			if !ok {
				return errors.New("phone disconnected")
			}
			switch {
			case line == "PONG":
				pending = time.Time{}
			case strings.HasPrefix(line, "CLIP "):
				text, err := base64.StdEncoding.DecodeString(line[5:])
				if err != nil || len(text) == 0 || len(text) > limit {
					continue
				}
				if push(ctx, url, text) != nil {
					return errors.New("could not send phone copy to the local UClip daemon")
				}
			case strings.HasPrefix(line, "ERR "):
				// Never log clipboard text; helper errors carry only its state.
				log.Printf("android: phone helper: %s", line[4:])
			}
		}
	}
}

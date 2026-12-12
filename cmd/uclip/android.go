package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/narasaka/universal-clipboard/android"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
	usync "github.com/narasaka/universal-clipboard/internal/sync"
)

const androidDex = "/data/local/tmp/uclip-server.dex"

// androidPairing is saved by setup. Serial is the phone's hardware serial
// (ro.serialno), which stays the same whether adb reaches it over USB or Wi-Fi.
type androidPairing struct {
	Serial  string `json:"serial"`
	Address string `json:"address,omitempty"` // ip:port for adb tcpip, if enabled
}

func androidPairingPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "android.json")
}

func loadAndroidPairing() (*androidPairing, error) {
	b, err := os.ReadFile(androidPairingPath())
	if err != nil {
		return nil, err
	}
	var p androidPairing
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if p.Serial == "" {
		return nil, errors.New("pairing has no serial")
	}
	return &p, nil
}

type adbDevice struct {
	Transport string // what adb -s takes: USB serial, ip:port or mDNS name
	State     string // device, unauthorized, offline, ...
}

func (d adbDevice) network() bool {
	return strings.Contains(d.Transport, ":") || strings.Contains(d.Transport, "._adb-tls-connect.")
}

// adbPath lets the service use the adb that setup found, even off PATH.
func adbPath() string {
	if p := os.Getenv("UCLIP_ADB"); p != "" {
		return p
	}
	return "adb"
}

func adb(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, adbPath(), args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return out, fmt.Errorf("adb %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
		}
		return out, fmt.Errorf("adb %s: %w", args[0], err)
	}
	return out, nil
}

func adbDevices(ctx context.Context) ([]adbDevice, error) {
	out, err := adb(ctx, "devices")
	if err != nil {
		return nil, err
	}
	var devices []adbDevice
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] != "List" {
			devices = append(devices, adbDevice{fields[0], fields[1]})
		}
	}
	return devices, nil
}

func adbShell(ctx context.Context, transport string, command string) (string, error) {
	out, err := adb(ctx, "-s", transport, "shell", command)
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\r", "")), err
}

// pairAndroid waits for one authorized phone on USB and saves its serial.
func pairAndroid(ctx context.Context, wifi bool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	fmt.Println("Waiting for an Android phone over USB (2 min, Ctrl+C to cancel).")
	fmt.Println("On the phone, turn on Settings > Developer options > USB debugging.")
	var phone adbDevice
	hinted := false
	for {
		devices, err := adbDevices(ctx)
		if err != nil {
			return err
		}
		var usb []adbDevice
		for _, d := range devices {
			if !d.network() {
				usb = append(usb, d)
			}
		}
		if len(usb) > 1 {
			return errors.New("leave only one Android phone connected by USB and retry")
		}
		if len(usb) == 1 && usb[0].State == "device" {
			phone = usb[0]
			break
		}
		if len(usb) == 1 && usb[0].State == "unauthorized" && !hinted {
			fmt.Println("Unlock the phone and tap Allow on the USB debugging prompt.")
			hinted = true
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errors.New("no authorized Android phone found. Check the USB data cable and USB debugging, then rerun setup")
			}
			return errors.New("Android pairing canceled")
		case <-time.After(time.Second):
		}
	}

	serial, err := adbShell(ctx, phone.Transport, "getprop ro.serialno")
	if err != nil || serial == "" {
		return fmt.Errorf("read phone serial: %v", err)
	}
	model, _ := adbShell(ctx, phone.Transport, "getprop ro.product.model")
	release, _ := adbShell(ctx, phone.Transport, "getprop ro.build.version.release")
	sdk, _ := adbShell(ctx, phone.Transport, "getprop ro.build.version.sdk")
	if n := atoi(sdk); n > 0 && n < 29 {
		return fmt.Errorf("Android %s is too old. UClip needs Android 10 or newer", release)
	}
	if xiaomi(ctx, phone.Transport) {
		// HyperOS and MIUI hide other apps' copies from adb unless this
		// Xiaomi permission (MIUIOP 10053, read clipboard) is allowed.
		if _, err := adbShell(ctx, phone.Transport, "appops set com.android.shell "+xiaomiClipboardOp+" allow"); err != nil {
			return fmt.Errorf("allow clipboard reads on this Xiaomi phone: %w", err)
		}
		fmt.Println("Allowed adb to read the clipboard (Xiaomi permission MIUIOP 10053).")
	}
	pairing := androidPairing{Serial: serial}
	if wifi {
		addr, err := enableAdbWifi(ctx, phone.Transport)
		if err != nil {
			return err
		}
		pairing.Address = addr
	}
	b, _ := json.MarshalIndent(pairing, "", "  ")
	if err := installFile(androidPairingPath(), append(b, '\n')); err != nil {
		return err
	}
	fmt.Printf("Paired %s on Android %s.\n", model, release)
	if atoi(sdk) >= 31 {
		fmt.Println(`Android shows "Shell pasted from your clipboard" for each copy UClip syncs.`)
		fmt.Println("To hide it for all apps, turn off Settings > Privacy > Show clipboard access.")
	}
	return nil
}

// xiaomiClipboardOp is HyperOS's own "read clipboard" app-op. Without it,
// the shell user only sees clips it wrote itself.
const xiaomiClipboardOp = "10053"

func xiaomi(ctx context.Context, transport string) bool {
	for _, prop := range []string{"ro.mi.os.version.name", "ro.miui.ui.version.name"} {
		if v, err := adbShell(ctx, transport, "getprop "+prop); err == nil && v != "" {
			return true
		}
	}
	return false
}

var inetAddr = regexp.MustCompile(`inet (\d+\.\d+\.\d+\.\d+)/`)

// enableAdbWifi switches adbd to also listen on TCP 5555. The phone keeps
// this until it restarts; after a restart, plug in USB and rerun setup.
func enableAdbWifi(ctx context.Context, transport string) (string, error) {
	out, _ := adbShell(ctx, transport, "ip -f inet addr show wlan0")
	m := inetAddr.FindStringSubmatch(out)
	if m == nil {
		return "", errors.New("connect the phone to Wi-Fi and rerun setup")
	}
	if _, err := adb(ctx, "-s", transport, "tcpip", "5555"); err != nil {
		return "", err
	}
	return m[1] + ":5555", nil
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// androidOrigin tags copies from the phone so the bridge skips its own
// copies when the engine hands them back.
const androidOrigin = "Android (ADB)"

type androidBridge struct {
	pairing *androidPairing
	engine  *usync.Engine
	limit   int
	logger  *log.Logger
	// adb transport -> hardware serial, so polling skips repeated getprop calls.
	serials     map[string]string
	lastConnect time.Time
}

// startAndroid runs Android sync inside the daemon when a phone is paired.
func startAndroid(ctx context.Context, cfg *config.Config, engine *usync.Engine, logger *log.Logger, wg *sync.WaitGroup) {
	if !cfg.AndroidEnabled {
		return
	}
	pairing, err := loadAndroidPairing()
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Printf("Android sync off: read %s: %v", androidPairingPath(), err)
		return
	}
	if _, err := exec.LookPath(adbPath()); err != nil {
		logger.Printf("Android sync off: install adb (android-tools): %v", err)
		return
	}
	b := &androidBridge{
		pairing: pairing,
		engine:  engine,
		limit:   cfg.MaxPayloadBytes(),
		logger:  logger,
		serials: map[string]string{},
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.run(ctx)
	}()
}

func (b *androidBridge) run(ctx context.Context) {
	waiting := false
	for ctx.Err() == nil {
		transport, link := b.find(ctx)
		if transport == "" {
			if !waiting {
				b.logger.Println("android: waiting for the paired phone")
				waiting = true
			}
		} else {
			waiting = false
			err := b.session(ctx, transport, link)
			if ctx.Err() != nil {
				return
			}
			// Never log clipboard text; errors here carry only adb state.
			b.logger.Printf("android: sync interrupted: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
}

// find returns the adb transport of the paired phone, preferring USB.
func (b *androidBridge) find(ctx context.Context) (string, string) {
	devices, err := adbDevices(ctx)
	if err != nil {
		return "", ""
	}
	var wifi string
	for _, d := range devices {
		if d.State != "device" {
			continue
		}
		serial, ok := b.serials[d.Transport]
		if !ok {
			serial, err = adbShell(ctx, d.Transport, "getprop ro.serialno")
			if err != nil {
				continue
			}
			b.serials[d.Transport] = serial
		}
		if serial != b.pairing.Serial {
			continue
		}
		if !d.network() {
			return d.Transport, "USB"
		}
		wifi = d.Transport
	}
	if wifi != "" {
		return wifi, "Wi-Fi"
	}
	// Android 11+ wireless debugging reconnects through adb's mDNS on its own.
	// For adb tcpip, reconnect to the saved address at most every 15 seconds.
	if b.pairing.Address != "" && time.Since(b.lastConnect) > 15*time.Second {
		b.lastConnect = time.Now()
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = adb(cctx, "connect", b.pairing.Address)
		cancel()
		delete(b.serials, b.pairing.Address)
	}
	return "", ""
}

func (b *androidBridge) session(parent context.Context, transport, link string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Replace the file by rename: a helper still running from a dropped
	// connection keeps its old copy mapped and would crash on an overwrite.
	push := exec.CommandContext(ctx, adbPath(), "-s", transport, "shell", "-T", "cat > "+androidDex+".tmp && mv "+androidDex+".tmp "+androidDex)
	push.Stdin = bytes.NewReader(android.Server)
	if out, err := push.CombinedOutput(); err != nil {
		return fmt.Errorf("copy helper to phone: %v %s", err, strings.TrimSpace(string(out)))
	}

	if xiaomi(ctx, transport) {
		if mode, _ := adbShell(ctx, transport, "appops get com.android.shell "+xiaomiClipboardOp); !strings.Contains(mode, "allow") {
			b.logger.Println("android: this Xiaomi phone hides its copies from adb, so only computer-to-phone sync works. Rerun uclip setup --android to allow it")
		}
	}

	cmd := exec.CommandContext(ctx, adbPath(), "-s", transport, "shell", "-T",
		fmt.Sprintf("CLASSPATH=%s app_process / %s %d", androidDex, android.Main, b.limit))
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
		sc.Buffer(make([]byte, 64<<10), b.limit*4/3+1024)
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

	clips, unsubscribe := b.engine.Subscribe()
	defer unsubscribe()

	b.logger.Printf("android: connected via %s, ready for copy and paste", link)

	errc := make(chan error, 3)
	var writeMu sync.Mutex
	send := func(line string) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err := io.WriteString(stdin, line+"\n")
		return err
	}

	// Linux and other peers -> phone.
	go func() {
		for {
			var item *protocol.ClipboardItem
			select {
			case <-ctx.Done():
				return
			case item = <-clips:
			}
			if item.Kind != protocol.KindText || len(item.Data) == 0 ||
				item.OriginName == androidOrigin || len(item.Data) > b.limit {
				continue
			}
			if err := send("SET " + base64.StdEncoding.EncodeToString(item.Data)); err != nil {
				errc <- fmt.Errorf("write to phone: %w", err)
				return
			}
		}
	}()

	// A Wi-Fi link can drop silently. Ping the helper and expect PONG.
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	var pending time.Time

	// Phone -> Linux and other peers.
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			return err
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
				if err != nil || len(text) == 0 {
					continue
				}
				if err := b.pushText(ctx, text); err != nil {
					return err
				}
			case strings.HasPrefix(line, "ERR "):
				b.logger.Printf("android: phone helper: %s", line[4:])
			}
		}
	}
}

func (b *androidBridge) pushText(ctx context.Context, text []byte) error {
	item := &protocol.ClipboardItem{Kind: protocol.KindText, Data: text}
	item.Finalize("android-adb", "android", androidOrigin)
	if _, err := b.engine.HandleRemoteItem(ctx, item, true); err != nil {
		return fmt.Errorf("apply phone copy: %w", err)
	}
	return nil
}

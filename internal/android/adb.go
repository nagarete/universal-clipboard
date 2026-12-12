package android

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type device struct {
	transport string // what adb -s takes: USB serial, ip:port or mDNS name
	state     string // device, unauthorized, offline, ...
}

func (d device) network() bool {
	return strings.Contains(d.transport, ":") || strings.Contains(d.transport, "._adb-tls-connect.")
}

// ADBPath is the adb the bridge runs. Setup records an absolute path in
// UCLIP_ADB so the service finds adb even when it is not on PATH.
func ADBPath() string {
	if p := os.Getenv("UCLIP_ADB"); p != "" {
		return p
	}
	return "adb"
}

func adb(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ADBPath(), args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return out, fmt.Errorf("adb %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
		}
		return out, fmt.Errorf("adb %s: %w", args[0], err)
	}
	return out, nil
}

func devices(ctx context.Context) ([]device, error) {
	out, err := adb(ctx, "devices")
	if err != nil {
		return nil, err
	}
	var list []device
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] != "List" {
			list = append(list, device{fields[0], fields[1]})
		}
	}
	return list, nil
}

func shell(ctx context.Context, transport, command string) (string, error) {
	out, err := adb(ctx, "-s", transport, "shell", command)
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\r", "")), err
}

// xiaomiClipboardOp is HyperOS's own "read clipboard" app-op. Without it,
// the shell user only sees clips it wrote itself.
const xiaomiClipboardOp = "10053"

func xiaomi(ctx context.Context, transport string) bool {
	for _, prop := range []string{"ro.mi.os.version.name", "ro.miui.ui.version.name"} {
		if v, err := shell(ctx, transport, "getprop "+prop); err == nil && v != "" {
			return true
		}
	}
	return false
}

var inetAddr = regexp.MustCompile(`inet (\d+\.\d+\.\d+\.\d+)/`)

// enableWifi switches adbd to also listen on TCP 5555. The phone keeps
// this until it restarts; after a restart, plug in USB and rerun setup.
func enableWifi(ctx context.Context, transport string) (string, error) {
	out, _ := shell(ctx, transport, "ip -f inet addr show wlan0")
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

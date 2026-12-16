package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/config"
)

type parsedTask struct {
	UserID string `xml:"Triggers>LogonTrigger>UserId"`
	Exec   struct {
		Command   string
		Arguments string
	} `xml:"Actions>Exec"`
	Battery string `xml:"Settings>DisallowStartIfOnBatteries"`
}

func parseTask(t *testing.T, text string) parsedTask {
	t.Helper()
	var task parsedTask
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := decoder.Decode(&task); err != nil {
		t.Fatal(err)
	}
	return task
}

func useTestService(t *testing.T) {
	t.Helper()
	var suffix [8]byte
	rand.Read(suffix[:])
	id := hex.EncodeToString(suffix[:])
	event, name := stopEvent, taskName
	stopEvent = windows.StringToUTF16Ptr(`Local\dev.narasaka.uclip.test-` + id)
	taskName = func() string { return "UClip-test-" + id }
	t.Cleanup(func() { stopEvent, taskName = event, name })
}

func TestTaskRunsExecutableHidden(t *testing.T) {
	bin := `C:\Program Files\R&D <tools>\uclip.exe`
	task := parseTask(t, taskXML(bin, "S-1-5-21-1", nil))
	if task.Exec.Command != "conhost.exe" || task.Exec.Arguments != `--headless "C:\Program Files\R&D <tools>\uclip.exe" up --service` {
		t.Fatalf("action %+v", task.Exec)
	}
	if task.UserID != "S-1-5-21-1" || task.Battery != "false" {
		t.Fatalf("task %+v", task)
	}
}

func TestLogonTaskKeepsSetupEnvironment(t *testing.T) {
	shell := t.TempDir()
	t.Chdir(shell)
	want := map[string]string{
		"XDG_CONFIG_HOME":            `R&D cfg %USERPROFILE%`,
		"TS_SOCKET":                  `\\.\pipe\tailscale "test"\`,
		"ADB_SERVER_SOCKET":          "tcp:localhost:5038",
		"ANDROID_ADB_SERVER_ADDRESS": "192.0.2.8",
		"ANDROID_ADB_SERVER_PORT":    "15041",
	}
	for key, value := range want {
		t.Setenv(key, value)
	}
	env, err := setupEnv()
	if err != nil {
		t.Fatal(err)
	}
	want["XDG_CONFIG_HOME"] = filepath.Join(shell, want["XDG_CONFIG_HOME"])
	task := parseTask(t, taskXML(`C:\Program Files\uclip.exe`, "S-1-5-21-1", env))
	args, err := windows.DecomposeCommandLine(task.Exec.Arguments)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) < 4 || args[0] != "--headless" || !slices.Equal(args[2:4], []string{"up", "--service"}) {
		t.Fatalf("arguments %q", args)
	}
	for key := range want {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}

	cmd := command()
	up := cmd.Command("up")
	var configPath string
	var phoneBridges bool
	got := map[string]string{}
	up.Action = func(_ context.Context, c *cli.Command) error {
		configPath, phoneBridges = c.String("config"), usePhoneBridges(c)
		for key := range want {
			got[key] = os.Getenv(key)
		}
		return nil
	}
	serviceArgs := slices.DeleteFunc(slices.Clone(args[2:]), func(arg string) bool { return arg == "--service" })
	if err := cmd.Run(context.Background(), append([]string{"uclip"}, serviceArgs...)); err != nil {
		t.Fatal(err)
	}
	if wantPath := filepath.Join(want["XDG_CONFIG_HOME"], "uclip", "config.json"); configPath != wantPath {
		t.Fatalf("service reads %s, want %s", configPath, wantPath)
	}
	if !phoneBridges {
		t.Fatal("service config is not the default profile, so phone sync would not run")
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("%s = %q, want %q", key, got[key], value)
		}
	}
}

func TestStartReadsTheConfigOfTheLogonTask(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "service config")
	task := taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "shell config"))
	if err := useTaskEnv([]byte(task)); err != nil {
		t.Fatal(err)
	}
	if path, want := config.DefaultPath(), filepath.Join(dir, "uclip", "config.json"); path != want {
		t.Fatalf("uclip start checks %s, want %s", path, want)
	}
}

func TestServiceConfigKeepsOneDeviceID(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := config.DefaultPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"port": 9000}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadServiceConfig()
	if err != nil {
		t.Fatal(err)
	}
	service, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DeviceID != service.DeviceID || service.Port != 9000 {
		t.Fatalf("setup expects device %s on port %d, service uses %s on port %d", cfg.DeviceID, cfg.Port, service.DeviceID, service.Port)
	}
}

func TestStopSignalsRunningServiceWithoutTask(t *testing.T) {
	useTestService(t)
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	signalled := make(chan struct{})
	go func() {
		if event, _ := windows.WaitForSingleObject(h, 10_000); event == windows.WAIT_OBJECT_0 {
			close(signalled)
		}
		windows.CloseHandle(h)
	}()
	if err := manageService("stop"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signalled:
	case <-time.After(time.Second):
		t.Fatal("UClip was not signalled to stop")
	}
}

func TestStopReportsServiceItCannotSignal(t *testing.T) {
	useTestService(t)
	sd, err := windows.SecurityDescriptorFromString("D:P")
	if err != nil {
		t.Fatal(err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	h, err := windows.CreateEvent(sa, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := manageService("stop"); err == nil || errors.Is(err, errNoService) {
		t.Fatalf("stop returned %v for a running UClip it cannot signal", err)
	}
}

func TestStopWithoutServiceExplainsNothingIsInstalled(t *testing.T) {
	useTestService(t)
	if err := manageService("stop"); !errors.Is(err, errNoService) {
		t.Fatalf("stop returned %v, want %v", err, errNoService)
	}
}

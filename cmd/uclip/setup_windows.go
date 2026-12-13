package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
)

// Task names are machine-wide, so each user gets their own task.
func taskName() string {
	if account, err := user.Current(); err == nil {
		return "UClip-" + account.Uid
	}
	return "UClip"
}

var errAddrInUse error = windows.WSAEADDRINUSE

// Task Scheduler ends only the hidden console, not UClip inside it. The
// service exits when uclip stop signals this event, so phone bridges shut
// down cleanly. The event also shows whether the service is running.
var stopEvent = windows.StringToUTF16Ptr(`Local\dev.narasaka.uclip.stop`)

func logPath() string {
	dir, _ := os.UserCacheDir()
	return filepath.Join(dir, "uclip", "uclip.log")
}

// The task runs at login with the user's desktop clipboard. Windows
// Terminal would open a window for a console program, so a headless
// console hosts it instead. Laptops keep syncing on battery. A restart
// queues behind the console of the service that just stopped.
func taskXML(bin, sid string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>UClip desktop clipboard sync</Description></RegistrationInfo>
  <Triggers><LogonTrigger><UserId>%[2]s</UserId></LogonTrigger></Triggers>
  <Principals>
    <Principal id="Author"><UserId>%[2]s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>Queue</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author">
    <Exec><Command>conhost.exe</Command><Arguments>%[1]s</Arguments></Exec>
  </Actions>
</Task>
`, html.EscapeString(taskArgs(bin)), html.EscapeString(sid))
}

func taskArgs(bin string) string {
	return "--headless " + syscall.EscapeArg(bin) + " up --service"
}

func schtasks(args ...string) ([]byte, error) {
	out, err := exec.Command("schtasks", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("schtasks %s: %s", args[0], strings.TrimSpace(string(out)))
	}
	return out, nil
}

func taskExists() bool {
	_, err := schtasks("/Query", "/TN", taskName())
	return err == nil
}

func serviceRunning() bool {
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, stopEvent)
	if err != nil {
		return false
	}
	windows.CloseHandle(h)
	return true
}

func stopService() error {
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, stopEvent)
	if err != nil {
		return nil
	}
	err = windows.SetEvent(h)
	windows.CloseHandle(h)
	if err != nil {
		return fmt.Errorf("signal UClip to stop: %w", err)
	}
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !serviceRunning() {
			return nil
		}
	}
	return fmt.Errorf("UClip is still stopping. Check %s", logPath())
}

func checkService() error {
	if !taskExists() {
		return errNoService
	}
	return nil
}

// The service cannot listen while a foreground daemon holds the port.
func checkForeground(ctx context.Context, port int) error {
	if !serviceRunning() && daemonHealth(ctx, fmt.Sprintf("127.0.0.1:%d", port)).DeviceID != "" {
		return errors.New("stop the foreground uclip up with Ctrl+C before changing sync settings")
	}
	return nil
}

// Restart the service to apply settings, but start it only when asked.
func restartService(start bool) error {
	running := serviceRunning()
	if err := stopService(); err != nil {
		return err
	}
	if !running && !start {
		return nil
	}
	_, err := schtasks("/Run", "/TN", taskName())
	return err
}

func manageService(action string) error {
	if err := checkService(); err != nil {
		return err
	}
	if action == "stop" {
		return stopService()
	}
	if serviceRunning() {
		return nil
	}
	_, err := schtasks("/Run", "/TN", taskName())
	return err
}

func setupFlags() []cli.Flag { return phoneSetupFlags() }

func addPlatformCommands(cmd *cli.Command) {
	up := cmd.Command("up")
	up.Flags = append(up.Flags, &cli.BoolFlag{Name: "service", Hidden: true})
	up.Before = serviceMode
	addPhoneCommands(cmd)
}

// The scheduled task has no visible console, so the service writes to a
// log file and keeps the previous run's log beside it.
func serviceMode(ctx context.Context, c *cli.Command) (context.Context, error) {
	if !c.Bool("service") {
		return ctx, nil
	}
	path := logPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return ctx, err
	}
	os.Rename(path, strings.TrimSuffix(path, ".log")+".old.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return ctx, err
	}
	os.Stdout, os.Stderr = f, f
	log.SetOutput(f)
	debug.SetCrashOutput(f, debug.CrashOptions{})

	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		return ctx, fmt.Errorf("create stop event: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		windows.WaitForSingleObject(h, windows.INFINITE)
		cancel()
	}()
	return ctx, nil
}

func runSetup(ctx context.Context, c *cli.Command) error {
	useIPhone, useAndroid := c.Bool("iphone"), c.Bool("android")
	wifi, reuse := c.Bool("wifi"), c.Bool("reuse")
	hasPhone := useIPhone || useAndroid
	if c.NArg() != 0 || (useIPhone && useAndroid) || (!hasPhone && (wifi || reuse)) {
		return fmt.Errorf("usage: uclip setup [--iphone | --android] [--wifi] [--reuse]")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	backend, err := openClipboard(clipboard.Options{})
	if err != nil {
		return err
	}
	backend.Close()
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}
	if useIPhone && reuse {
		if _, err := savedPhone(); err != nil {
			return err
		}
	}
	if err := checkForeground(ctx, cfg.Port); err != nil {
		return err
	}
	if useIPhone {
		if err := setupIPhone(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	if useAndroid {
		if err := setupAndroid(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	account, err := user.Current()
	if err != nil {
		return err
	}
	// schtasks reads task XML only as UTF-16.
	units := utf16.Encode([]rune("\ufeff" + taskXML(bin, account.Uid)))
	data := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(data[2*i:], u)
	}
	dir, err := os.MkdirTemp("", "uclip-task-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "task.xml")
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	if _, err := schtasks("/Create", "/TN", taskName(), "/XML", path, "/F"); err != nil {
		return err
	}
	// Restart a running service so it uses this executable.
	if err := stopService(); err != nil {
		return err
	}
	if _, err := schtasks("/Run", "/TN", taskName()); err != nil {
		return err
	}
	warnSharedPairing()
	logs := `Logs    Get-Content -Wait "` + logPath() + `"`
	if !hasPhone {
		setupComplete("Desktop sync starts automatically at login.", "Status  uclip status", logs)
		return nil
	}
	return phoneSetupComplete(cfg, useIPhone, useAndroid, wifi, reuse, logs)
}

// Leave other installations and a stopped service alone.
func restartUpgradedServices(bin string) error {
	if !serviceRunning() {
		return nil
	}
	task, err := queryTask()
	if err != nil {
		return fmt.Errorf("read the UClip task: %w", err)
	}
	// Paths are case-insensitive.
	if !strings.Contains(strings.ToLower(html.UnescapeString(task)), strings.ToLower(taskArgs(bin))) {
		return nil
	}
	if err := stopService(); err != nil {
		return err
	}
	_, err = schtasks("/Run", "/TN", taskName())
	return err
}

// schtasks prints in the console code page, which can differ from UTF-8.
// Without a console it uses the ANSI code page, so the output decodes the
// same way however uclip was started.
func queryTask() (string, error) {
	cmd := exec.Command("schtasks", "/Query", "/TN", taskName(), "/XML")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		return "", errors.New(strings.TrimSpace(string(exit.Stderr)))
	}
	if err != nil || len(out) == 0 {
		return "", err
	}
	n, err := windows.MultiByteToWideChar(windows.GetACP(), 0, &out[0], int32(len(out)), nil, 0)
	if err != nil {
		return "", err
	}
	units := make([]uint16, n)
	if _, err := windows.MultiByteToWideChar(windows.GetACP(), 0, &out[0], int32(len(out)), &units[0], n); err != nil {
		return "", err
	}
	return string(utf16.Decode(units)), nil
}

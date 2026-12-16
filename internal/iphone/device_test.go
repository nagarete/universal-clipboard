package iphone

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

func TestUSBSelection(t *testing.T) {
	usb := ios.DeviceEntry{Properties: ios.DeviceProperties{ConnectionType: "USB", SerialNumber: "one"}}
	wifi := ios.DeviceEntry{Properties: ios.DeviceProperties{ConnectionType: "Network", SerialNumber: "two"}}
	other := wifi
	other.Properties.ConnectionType = "USB"
	for _, tc := range []struct {
		devices   []ios.DeviceEntry
		id, want  string
		ambiguous bool
	}{
		{[]ios.DeviceEntry{wifi}, "", "", false},
		{[]ios.DeviceEntry{wifi, usb}, "", "one", false},
		{[]ios.DeviceEntry{usb, other}, "", "", true},
		{[]ios.DeviceEntry{usb, other}, "two", "two", false},
		{[]ios.DeviceEntry{usb}, "two", "", false},
	} {
		d, err := usbPhone(tc.devices, tc.id)
		if d.Properties.SerialNumber != tc.want || (err != nil) != tc.ambiguous {
			t.Fatalf("%v: %v %v", tc, d, err)
		}
	}
}

func servePhone(t *testing.T, beforeRefusal func(string), pairErrors ...string) chan bool {
	path := filepath.Join(t.TempDir(), "mux")
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&key.PublicKey)})
	var paired atomic.Bool
	paired.Store(len(pairErrors) == 0)
	var pairAttempts atomic.Int32
	settings := make(chan bool, 2)
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				mux := ios.NewUsbMuxConnection(ios.NewDeviceConnectionWithConn(c))
				for {
					msg, err := mux.ReadMessage()
					if err != nil {
						return
					}
					req, _ := ios.ParsePlist(msg.Payload)
					switch req["MessageType"] {
					case "ListDevices":
						mux.Send(dict{"DeviceList": []any{dict{"Properties": dict{"ConnectionType": "USB", "SerialNumber": "one"}}}})
					case "ReadBUID":
						mux.Send(dict{"BUID": "host"})
					case "ReadPairRecord":
						if paired.Load() {
							mux.Send(ios.PairRecordData{PairRecordData: ios.ToPlistBytes(ios.PairRecord{HostID: "paired"})})
						} else {
							mux.Send(dict{"Number": 2})
						}
					case "SavePairRecord":
						paired.Store(true)
						mux.Send(dict{"Number": 0})
					case "Connect":
						mux.Send(dict{"Number": 0})
						phone := ios.NewPlistCodecReadWriter(c, c)
						for {
							var r dict
							if phone.Read(&r) != nil {
								return
							}
							switch r["Request"] {
							case "Pair":
								if attempt := int(pairAttempts.Add(1)) - 1; attempt < len(pairErrors) {
									if beforeRefusal != nil {
										beforeRefusal(pairErrors[attempt])
									}
									phone.Write(dict{"Request": "Pair", "Error": pairErrors[attempt]})
								} else {
									phone.Write(dict{"Request": "Pair", "EscrowBag": []byte("escrow")})
								}
							case "StartSession":
								phone.Write(dict{"SessionID": "test"})
							case "GetValue":
								values := dict{"ProductType": "iPhone", "UniqueDeviceID": "one", "DeveloperModeStatus": true, "DevicePublicKey": publicKey, "WiFiAddress": "00:00:00:00:00:00"}
								phone.Write(dict{"Value": values[r["Key"].(string)]})
							case "SetValue":
								if r["Key"] != "EnableWifiConnections" || r["Domain"] != "com.apple.mobile.wireless_lockdown" {
									t.Error("unexpected setting")
								}
								settings <- r["Value"].(bool)
								phone.Write(dict{"Request": "SetValue"})
							case "StopSession":
								phone.Write(dict{"Request": "StopSession"})
								return
							}
						}
					}
				}
			}()
		}
	}()
	return settings
}

func TestTrustedUSBSetup(t *testing.T) {
	settings := servePhone(t, nil)
	for _, wifi := range []bool{false, true} {
		id, err := Pair(t.Context(), "", wifi)
		if err != nil || id != "one" {
			t.Fatalf("id=%q err=%v", id, err)
		}
		if wifi && (len(settings) != 1 || !<-settings) {
			t.Fatal("Wi-Fi was not enabled")
		}
		if len(settings) != 0 {
			t.Fatal("unexpected Wi-Fi change")
		}
	}
	if err := DisableWifi(t.Context(), "one"); err != nil || len(settings) != 1 || <-settings {
		t.Fatalf("disable: %v", err)
	}
	if _, err := Pair(t.Context(), "other", true); err == nil {
		t.Fatal("accepted different device")
	}
}

func captureStderr(t *testing.T, run func()) string {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	type capture struct {
		output []byte
		err    error
	}
	captured := make(chan capture, 1)
	go func() {
		output, err := io.ReadAll(reader)
		reader.Close()
		captured <- capture{output, err}
	}()
	stderr := os.Stderr
	os.Stderr = writer
	func() {
		defer func() {
			os.Stderr = stderr
			writer.Close()
		}()
		run()
	}()
	result := <-captured
	if result.err != nil {
		t.Fatal(result.err)
	}
	return string(result.output)
}

func TestPairWaitsForLockedPhone(t *testing.T) {
	servePhone(t, nil, "PasswordProtected", "PasswordProtected", "PairingDialogResponsePending")
	output := captureStderr(t, func() {
		id, err := Pair(t.Context(), "", false)
		if err != nil || id != "one" {
			t.Errorf("id=%q err=%v", id, err)
		}
	})
	if n := strings.Count(output, "Unlock the iPhone to continue."); n != 1 {
		t.Fatalf("unlock prompt shown %d times:\n%s", n, output)
	}
}

func TestPairStopsWhenTrustDenied(t *testing.T) {
	servePhone(t, nil, "UserDeniedPairing")
	if _, err := Pair(t.Context(), "", false); err == nil || !strings.Contains(err.Error(), "UserDeniedPairing") {
		t.Fatalf("err=%v", err)
	}
}

func TestPairCanceledWhileLocked(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	servePhone(t, func(string) { cancel() }, "PasswordProtected")
	if _, err := Pair(ctx, "", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestWaitCanceled(t *testing.T) {
	t.Setenv("USBMUXD_SOCKET_ADDRESS", filepath.Join(t.TempDir(), "absent"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitUSB(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTunnelPacketBoundaries(t *testing.T) {
	packet := make([]byte, 100)
	packet[0] = 0x60
	binary.BigEndian.PutUint16(packet[4:], 60)
	data := bytes.Repeat(packet, 2)
	for _, r := range []io.Reader{bytes.NewReader(data), iotest.OneByteReader(bytes.NewReader(data))} {
		for range 2 {
			got, err := readPacket(r, 1280)
			if err != nil || !bytes.Equal(got, packet) {
				t.Fatalf("packet length %d, err=%v", len(got), err)
			}
		}
	}
	if _, err := readPacket(bytes.NewReader(packet), 80); err == nil {
		t.Fatal("accepted oversized packet")
	}
}

func TestWirelessHeartbeat(t *testing.T) {
	client, device := net.Pipe()
	defer device.Close()
	device.SetDeadline(time.Now().Add(time.Second))
	go answerHeartbeat(client)
	codec := ios.NewPlistCodecReadWriter(device, device)
	for range 3 {
		if err := codec.Write(dict{"Command": "Marco"}); err != nil {
			t.Fatal(err)
		}
		var reply dict
		if err := codec.Read(&reply); err != nil || reply["Command"] != "Polo" {
			t.Fatalf("heartbeat %v, %v", reply, err)
		}
	}
}

func TestCancelStalledUSB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mux")
	t.Setenv("USBMUXD_SOCKET_ADDRESS", path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := waitUSB(ctx, ""); done <- err }()
	listener.(*net.UnixListener).SetDeadline(time.Now().Add(2 * time.Second))
	c, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waitUSB blocked on usbmuxd")
	}
}

func TestWifiRequiresAcknowledgment(t *testing.T) {
	for _, reply := range []dict{{}, {"Request": "GetValue"}, {"Request": "SetValue", "Error": "Rejected"}} {
		host, peer := net.Pipe()
		host.SetDeadline(time.Now().Add(time.Second))
		go func() {
			defer peer.Close()
			codec := ios.NewPlistCodecReadWriter(peer, peer)
			var req dict
			codec.Read(&req)
			codec.Write(reply)
		}()
		if err := setWifi(ios.NewLockDownConnection(ios.NewDeviceConnectionWithConn(host)), true); err == nil {
			t.Fatal("accepted", reply)
		}
		host.Close()
	}
}

func TestServicePortRange(t *testing.T) {
	services := dict{boardService: dict{"Port": "65536"}, notificationService: dict{"Port": "65535"}}
	ports, err := servicePorts(dict{"MessageType": "Handshake", "Properties": dict{"UniqueDeviceID": "phone"}, "Services": services}, "phone")
	if err != nil || ports.board != 0 || ports.notifications != 65535 {
		t.Fatal(ports, err)
	}
}

func TestStalledMuxFallsBackToSavedPair(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "mux")
	t.Setenv("USBMUXD_SOCKET_ADDRESS", path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := filepath.Join(home, ".local/share/pymobiledevice3")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.plist"), ios.ToPlistBytes(ios.PairRecord{HostID: "saved"}), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	done := make(chan ios.PairRecord, 1)
	go func() { record, _ := pairRecord(ctx, "fixture"); done <- record }()
	listener.(*net.UnixListener).SetDeadline(time.Now().Add(time.Second))
	c, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case record := <-done:
		if record.HostID != "saved" {
			t.Fatal("missing fallback record")
		}
	case <-time.After(time.Second):
		t.Fatal("ReadPair did not respect context")
	}
}

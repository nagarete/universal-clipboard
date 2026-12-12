package main

import "testing"

func TestAdbDeviceNetwork(t *testing.T) {
	for transport, want := range map[string]bool{
		"R5CT0000000":       false,
		"emulator-5554":     false,
		"192.168.1.20:5555": true,
		"adb-R5CT0000000-AbCdEf._adb-tls-connect._tcp": true,
	} {
		if got := (adbDevice{Transport: transport}).network(); got != want {
			t.Errorf("%s: got %v, want %v", transport, got, want)
		}
	}
}

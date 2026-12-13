package android

import "testing"

func TestInstanceIDFromInterfacePath(t *testing.T) {
	for path, want := range map[string]string{
		`\\?\USB#VID_2717&PID_FF48&MI_01#7&1A2B3C&0&0001#{f72fe0d4-cbcb-407d-8814-9ed673d0dd6b}`: `USB\VID_2717&PID_FF48&MI_01\7&1A2B3C&0&0001`,
		`\\?\usb#vid_18d1&pid_4ee7#0A1B2C3D#{f72fe0d4-cbcb-407d-8814-9ed673d0dd6b}`:              `usb\vid_18d1&pid_4ee7\0A1B2C3D`,
	} {
		if got := instanceID(path); got != want {
			t.Errorf("instanceID(%q) = %q, want %q", path, got, want)
		}
	}
	if got := usbSerial(`\\?\usb#vid_18d1&pid_4ee7#0A1B2C3D#{f72fe0d4-cbcb-407d-8814-9ed673d0dd6b}`); got != "0A1B2C3D" {
		t.Errorf("serial %q", got)
	}
	if got := usbSerial(`\\?\usb#vid_18d1&pid_4ee7#5&2b1e&0&3#{f72fe0d4-cbcb-407d-8814-9ed673d0dd6b}`); got != "" {
		t.Errorf("made-up serial %q", got)
	}
}

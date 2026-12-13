package android

import "testing"

func TestSerialFromInterfacePath(t *testing.T) {
	for path, want := range map[string]string{
		`\\?\USB#VID_2717&PID_FF48&MI_01#7&1A2B3C&0&0001#{f72fe0d4-cbcb-407d-8814-9ed673d0dd6b}`: `USB\VID_2717&PID_FF48&MI_01\7&1A2B3C&0&0001`,
		`\\?\usb#vid_18d1&pid_4ee7#0a1b2c3d#{f72fe0d4-cbcb-407d-8814-9ed673d0dd6b}`:              `usb\vid_18d1&pid_4ee7\0a1b2c3d`,
	} {
		if got := instanceID(path); got != want {
			t.Errorf("instanceID(%q) = %q, want %q", path, got, want)
		}
	}
	for id, want := range map[string]string{
		`USB\VID_18D1&PID_4EE7\0a1B2c3D`:   "0a1B2c3D",
		`USB\VID_18D1&PID_4EE7\5&2B1E&0&3`: "",
		"":                                 "",
	} {
		if got := serialFromID(id); got != want {
			t.Errorf("serialFromID(%q) = %q, want %q", id, got, want)
		}
	}
}

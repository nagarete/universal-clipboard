package main

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestTaskRunsExecutableHidden(t *testing.T) {
	bin := `C:\Program Files\R&D <tools>\uclip.exe`
	var task struct {
		UserID string `xml:"Triggers>LogonTrigger>UserId"`
		Exec   struct {
			Command   string
			Arguments string
		} `xml:"Actions>Exec"`
		Battery string `xml:"Settings>DisallowStartIfOnBatteries"`
	}
	decoder := xml.NewDecoder(strings.NewReader(taskXML(bin, "S-1-5-21-1")))
	decoder.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := decoder.Decode(&task); err != nil {
		t.Fatal(err)
	}
	if task.Exec.Command != "conhost.exe" || task.Exec.Arguments != `--headless "C:\Program Files\R&D <tools>\uclip.exe" up --service` {
		t.Fatalf("action %+v", task.Exec)
	}
	if task.UserID != "S-1-5-21-1" || task.Battery != "false" {
		t.Fatalf("task %+v", task)
	}
}

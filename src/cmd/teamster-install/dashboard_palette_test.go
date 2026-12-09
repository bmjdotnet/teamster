package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDashboardPaletteInSync(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	script, err := filepath.Abs("../../../scripts/dashboard-palette.py")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-I", script, "--check").CombinedOutput()
	if err != nil {
		t.Fatalf("dashboards are out of sync with scripts/dashboard-palette.py; run it without --check:\n%s", out)
	}
}

func TestDashboardModelLabelInSync(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	script, err := filepath.Abs("../../../scripts/dashboard-model-label.py")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-I", script, "--check").CombinedOutput()
	if err != nil {
		t.Fatalf("dashboards are out of sync with scripts/dashboard-model-label.py; run it without --check:\n%s", out)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kelchy/go-lib/monitoring/grafana"
)

func TestExamplePrintsBundle(t *testing.T) {
	output, err := os.Create(filepath.Join(t.TempDir(), "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	original := os.Stdout
	t.Cleanup(func() { os.Stdout = original })
	os.Stdout = output
	main()
	os.Stdout = original
	if _, err := output.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	var bundle grafana.Bundle
	if err := json.NewDecoder(output).Decode(&bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.Dashboard.Dashboard["uid"] != "checkout" || len(bundle.Alerts) != 1 {
		t.Fatalf("unexpected checkout example: %+v", bundle)
	}
	rule := bundle.Alerts[0]
	if rule.UID != "checkout-low-success" || !rule.IsPaused || rule.For != "120s" ||
		rule.Annotations["__dashboardUid__"] != "checkout" || rule.Annotations["__panelId__"] != "1" {
		t.Fatalf("unexpected checkout alert: %+v", rule)
	}
}

func TestMustReportsDefinitionError(t *testing.T) {
	failure := errors.New("invalid example")
	defer func() {
		if recover() != failure {
			t.Fatal("expected example to stop with its definition error")
		}
	}()
	must("", failure)
}

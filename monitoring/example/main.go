// Run go run ./example from the monitoring module to print the Grafana
// request bodies. This example uses synthetic names and needs no credentials.
package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/kelchy/go-lib/monitoring"
	"github.com/kelchy/go-lib/monitoring/grafana"
)

func main() {
	success := monitoring.SLO{
		Total: monitoring.Counter{
			Name:   "checkout_requests_total",
			Labels: map[string]string{"environment": "demo"},
		},
		Good: monitoring.Counter{
			Name:   "checkout_requests_total",
			Labels: map[string]string{"environment": "demo", "result": "success"},
		},
		Window: 5 * time.Minute,
		Target: 0.99,
	}
	alert := success.Alert("checkout-low-success", "Checkout success below 99%", "warning", 2*time.Minute)
	dashboard := must(monitoring.New("checkout",
		monitoring.WithTitle("Checkout"),
		monitoring.WithPanel(monitoring.Panel{Title: "Successful checkouts (fraction)", Signal: "success"}),
		monitoring.WithAlert(alert),
	))
	target := grafana.Target{
		FolderUID:     "checkout-team",
		PrometheusUID: "demo-prometheus",
		Queries:       map[string]string{"success": must(grafana.SuccessRatio(success))},
	}
	bundle := must(grafana.Render(dashboard, target))
	fmt.Println(string(must(json.MarshalIndent(bundle, "", "  "))))
}

// The example definition is fixed, so an invalid value is a programming error.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

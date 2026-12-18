// SPDX-License-Identifier: AGPL-3.0-only

package controllermanager

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	"go.miloapis.com/openmeter-provider/internal/config"
)

// TestConfig_DeprecatedFieldsStillLoad: a configuration that still sets the
// invoice writer or who invoices new accounts keeps loading, though neither
// does anything now. The decoder is strict, so an unknown field would stop
// the controller manager from starting.
func TestConfig_DeprecatedFieldsStillLoad(t *testing.T) {
	data := []byte(`apiVersion: apiserver.config.miloapis.com/v1alpha1
kind: OpenMeterProviderOperator
metricsServer:
  bindAddress: ":8443"
openMeter:
  serverUrl: http://openmeter-api
  newAccounts: Billing
invoiceWriter:
  customChargePricing: custom-charge
`)
	var cfg config.OpenMeterProviderOperator
	if err := runtime.DecodeInto(codecs.UniversalDecoder(), data, &cfg); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if cfg.OpenMeter == nil || cfg.OpenMeter.ServerURL != "http://openmeter-api" {
		t.Errorf("openMeter = %+v", cfg.OpenMeter)
	}

	unknown := append(data, []byte("notAField: true\n")...)
	if err := runtime.DecodeInto(codecs.UniversalDecoder(), unknown, &cfg); err == nil {
		t.Error("an unknown field decoded; the decoder should be strict")
	}
}

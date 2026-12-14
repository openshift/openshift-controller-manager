package prometheus

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// gatherSamples renders a collector's metrics as sorted "name{label="value",...} value" lines, so a
// test can assert on exactly which series the collector exports. It uses a private registry rather
// than legacyregistry, which other tests in this package register into.
func gatherSamples(t *testing.T, collector *importStatusCollector) []string {
	t.Helper()

	registry := prometheus.NewRegistry()
	if err := registry.Register(collector); err != nil {
		t.Fatalf("failed to register collector: %v", err)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}

	samples := []string{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := make([]string, 0, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", label.GetName(), label.GetValue()))
			}
			samples = append(samples, fmt.Sprintf("%s{%s} %v",
				family.GetName(), strings.Join(labels, ","), metric.GetCounter().GetValue()))
		}
	}
	sort.Strings(samples)

	return samples
}

// TestCollectWithScheduledImportDisabled covers OCPBUGS-60635. Collect used to invoke both callbacks
// unconditionally, which panicked and killed the process whenever the scheduled callback was unset.
// RegisterImportCollector now fixes both callbacks before the collector is published to Prometheus,
// so the only remaining unset case is scheduled image import being disabled by configuration.
func TestCollectWithScheduledImportDisabled(t *testing.T) {
	tests := []struct {
		name            string
		cbScheduled     QueuedImageStreamFetcher
		expectedSamples []string
	}{
		{
			name:        "When scheduled image import is disabled, it should export only the normal counts without panicking",
			cbScheduled: nil,
			expectedSamples: []string{
				`openshift_imagestreamcontroller_error_count{reason="Unauthorized",registry="registry.redhat.io",scheduled="false"} 5`,
				`openshift_imagestreamcontroller_success_count{registry="quay.io",scheduled="false"} 15`,
				`openshift_imagestreamcontroller_success_count{registry="registry.redhat.io",scheduled="false"} 5`,
			},
		},
		{
			name:        "When scheduled image import is enabled, it should export the normal and the scheduled counts",
			cbScheduled: scheduledImportFetcher,
			expectedSamples: []string{
				`openshift_imagestreamcontroller_error_count{reason="Missing",registry="quay.io",scheduled="true"} 5`,
				`openshift_imagestreamcontroller_error_count{reason="Unauthorized",registry="registry.redhat.io",scheduled="false"} 5`,
				`openshift_imagestreamcontroller_success_count{registry="quay.io",scheduled="false"} 15`,
				`openshift_imagestreamcontroller_success_count{registry="quay.io",scheduled="true"} 6`,
				`openshift_imagestreamcontroller_success_count{registry="registry.redhat.io",scheduled="false"} 5`,
				`openshift_imagestreamcontroller_success_count{registry="registry.redhat.io",scheduled="true"} 12`,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collector := &importStatusCollector{
				cbCollectISCounts:        importFetcher,
				cbCollectScheduledCounts: test.cbScheduled,
			}

			samples := gatherSamples(t, collector)

			if !reflect.DeepEqual(samples, test.expectedSamples) {
				t.Errorf("unexpected samples\ngot:  %v\nwant: %v", samples, test.expectedSamples)
			}
		})
	}
}

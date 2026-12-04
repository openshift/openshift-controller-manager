package prometheus

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// gatherSamples renders a collector's metrics as sorted "name{label="value",...} value" lines, so a
// test can assert on exactly which series a partially initialized collector exports. It uses a
// private registry rather than legacyregistry, which other tests in this package register into.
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

// TestCollectWithPartiallyInitializedControllers covers OCPBUGS-60635. The normal and the scheduled
// image import controller register their callbacks independently, and the collector is exposed to
// Prometheus as soon as the first one does. Collect used to invoke both callbacks unconditionally,
// so a scrape arriving before the second controller was ready dereferenced a nil func value and
// killed the process.
func TestCollectWithPartiallyInitializedControllers(t *testing.T) {
	tests := []struct {
		name            string
		cbIS            QueuedImageStreamFetcher
		cbScheduled     QueuedImageStreamFetcher
		expectedSamples []string
	}{
		{
			name:        "When only the scheduled controller has registered, it should export just the scheduled counts without panicking",
			cbScheduled: scheduledImportFetcher,
			expectedSamples: []string{
				`openshift_imagestreamcontroller_error_count{reason="Missing",registry="quay.io",scheduled="true"} 5`,
				`openshift_imagestreamcontroller_success_count{registry="quay.io",scheduled="true"} 6`,
				`openshift_imagestreamcontroller_success_count{registry="registry.redhat.io",scheduled="true"} 12`,
			},
		},
		{
			name: "When only the normal controller has registered, it should export just the normal counts without panicking",
			cbIS: importFetcher,
			expectedSamples: []string{
				`openshift_imagestreamcontroller_error_count{reason="Unauthorized",registry="registry.redhat.io",scheduled="false"} 5`,
				`openshift_imagestreamcontroller_success_count{registry="quay.io",scheduled="false"} 15`,
				`openshift_imagestreamcontroller_success_count{registry="registry.redhat.io",scheduled="false"} 5`,
			},
		},
		{
			name:            "When neither controller has registered, it should export no counts without panicking",
			expectedSamples: []string{},
		},
		{
			name:        "When both controllers have registered, it should export the normal and the scheduled counts",
			cbIS:        importFetcher,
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
				cbCollectISCounts:        test.cbIS,
				cbCollectScheduledCounts: test.cbScheduled,
			}

			samples := gatherSamples(t, collector)

			if !reflect.DeepEqual(samples, test.expectedSamples) {
				t.Errorf("unexpected samples\ngot:  %v\nwant: %v", samples, test.expectedSamples)
			}
		})
	}
}

// TestCollectDuringControllerRegistration covers the OCPBUGS-60635 startup race directly: scrapes
// overlap the second controller's registration. Run with -race to catch unsynchronized access to
// the callback fields.
func TestCollectDuringControllerRegistration(t *testing.T) {
	t.Run("When controllers register while scrapes are in flight, it should serve every scrape without panicking", func(t *testing.T) {
		collector := &importStatusCollector{}

		registry := prometheus.NewRegistry()
		if err := registry.Register(collector); err != nil {
			t.Fatalf("failed to register collector: %v", err)
		}

		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()

			collector.setCollector(true, scheduledImportFetcher)
			collector.setCollector(false, importFetcher)
		}()

		go func() {
			defer wg.Done()

			for range 1000 {
				if _, err := registry.Gather(); err != nil {
					t.Errorf("failed to gather metrics: %v", err)
					return
				}
			}
		}()

		wg.Wait()

		if cbIS, cbScheduled := collector.collectors(); cbIS == nil || cbScheduled == nil {
			t.Error("expected both callbacks to be set once registration finished")
		}
	})
}

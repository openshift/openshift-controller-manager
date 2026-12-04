package prometheus

import (
	"sync"

	semver "github.com/blang/semver/v4"
	"github.com/prometheus/client_golang/prometheus"

	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"
)

const (
	separator          = "_"
	metricController   = "openshift_imagestreamcontroller"
	metricCount        = "count"
	metricSuccessCount = metricController + separator + "success" + separator + metricCount
	metricErrorCount   = metricController + separator + "error" + separator + metricCount

	labelScheduled = "scheduled"
	labelRegistry  = "registry"
	labelReason    = "reason"
)

// ImportErrorInfo contains dimensions of metricErrorCount
type ImportErrorInfo struct {
	Registry string
	Reason   string
}

// ImportSuccessCounts maps registry hostname (with port) to the count of successful imports. It serves as a
// container of counters for the success_count metric.
type ImportSuccessCounts map[string]uint64

// ImportErrorCounts serves as a container of counters for the error_count metric.
type ImportErrorCounts map[ImportErrorInfo]uint64

// QueuedImageStreamFetcher is a callback passed to the importStatusCollector that is supposed to be invoked
// by image import controller with the current state of counters.
type QueuedImageStreamFetcher func() (ImportSuccessCounts, ImportErrorCounts, error)

var (
	successCountDesc = prometheus.NewDesc(
		metricSuccessCount,
		"Counts successful image stream imports - both scheduled and not scheduled - per image registry",
		[]string{labelScheduled, labelRegistry},
		nil,
	)
	errorCountDesc = prometheus.NewDesc(
		metricErrorCount,
		"Counts number of failed image stream imports - both scheduled and not scheduled"+
			" - per image registry and failure reason",
		[]string{labelScheduled, labelRegistry, labelReason},
		nil,
	)

	isc          = importStatusCollector{}
	registerLock = sync.Mutex{}
)

type importStatusCollector struct {
	// cbCollectISCounts and cbCollectScheduledCounts are set independently by the normal and the
	// scheduled image import controller, and are read by Collect on Prometheus scrape goroutines.
	// Both accesses are serialized by createLock, and either may still be nil - see setCollector.
	cbCollectISCounts        QueuedImageStreamFetcher
	cbCollectScheduledCounts QueuedImageStreamFetcher
	isCreated                bool
	createOnce               sync.Once
	createLock               sync.RWMutex
}

// InitializeImportCollector is supposed to be called by image import controllers when they are prepared to
// serve requests. Once all the controllers register their callbacks, the collector registers the metrics with
// the prometheus.
func InitializeImportCollector(
	scheduled bool,
	cbCollectISCounts QueuedImageStreamFetcher,
) {
	registerLock.Lock()
	defer registerLock.Unlock()

	isc.setCollector(scheduled, cbCollectISCounts)

	if !isc.IsCreated() {
		legacyregistry.MustRegister(&isc)
		klog.V(4).Info("Image import controller metrics registered with prometherus")
	}
}

// setCollector stores the callback of a single image import controller.
//
// The normal and the scheduled image import controller run as independent goroutines and call
// InitializeImportCollector once each, after their own cache sync. The collector is registered with
// Prometheus as soon as the first of them arrives, so between the two calls one of the two callbacks
// is still nil while scrapes are already being served. Collect therefore has to tolerate a nil
// callback rather than assume both are set.
func (isc *importStatusCollector) setCollector(scheduled bool, cb QueuedImageStreamFetcher) {
	isc.createLock.Lock()
	defer isc.createLock.Unlock()

	if scheduled {
		isc.cbCollectScheduledCounts = cb
	} else {
		isc.cbCollectISCounts = cb
	}
}

// collectors returns the callbacks registered so far. Either return value may be nil, both while the
// controllers are still starting up and permanently when imageImport.disableScheduledImport is set,
// because the scheduled image import controller is then never started at all.
func (isc *importStatusCollector) collectors() (QueuedImageStreamFetcher, QueuedImageStreamFetcher) {
	isc.createLock.RLock()
	defer isc.createLock.RUnlock()

	return isc.cbCollectISCounts, isc.cbCollectScheduledCounts
}

// Create satisfies the k8s metrics.Registerable interface. It is called when the metric is
// registered with Prometheus via k8s metrics.
func (isc *importStatusCollector) Create(v *semver.Version) bool {
	isc.createOnce.Do(func() {
		isc.createLock.Lock()
		defer isc.createLock.Unlock()
		isc.isCreated = true
	})
	return isc.IsCreated()
}

// IsCreated indicates if the metrics were created and registered with Prometheus.
func (isc *importStatusCollector) IsCreated() bool {
	return isc.isCreated
}

func (isc *importStatusCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- successCountDesc
	ch <- errorCountDesc
}

// Collect gathers the counters of every image import controller that has registered a callback so
// far. A controller that has not registered yet simply contributes no metrics to this scrape; the
// nil checks keep a scrape that arrives before a controller is ready from panicking and taking the
// whole process down, since Prometheus runs Collect on its own goroutine where neither the HTTP
// handler nor utilruntime.HandleCrash can recover the panic.
func (isc *importStatusCollector) Collect(ch chan<- prometheus.Metric) {
	cbCollectISCounts, cbCollectScheduledCounts := isc.collectors()

	if cbCollectISCounts != nil {
		successCounts, errorCounts, err := cbCollectISCounts()
		if err != nil {
			klog.Errorf("Failed to collect image import metrics: %v", err)
			ch <- prometheus.NewInvalidMetric(successCountDesc, err)
		} else {
			pushSuccessCounts("false", successCounts, ch)
			pushErrorCounts("false", errorCounts, ch)
		}
	}

	if cbCollectScheduledCounts != nil {
		successCounts, errorCounts, err := cbCollectScheduledCounts()
		if err != nil {
			klog.Errorf("Failed to collect scheduled image import metrics: %v", err)
			ch <- prometheus.NewInvalidMetric(errorCountDesc, err)
		} else {
			pushSuccessCounts("true", successCounts, ch)
			pushErrorCounts("true", errorCounts, ch)
		}
	}
}

func (isc *importStatusCollector) ClearState() {
	isc.createLock.Lock()
	defer isc.createLock.Unlock()
	isc.isCreated = false
}

func (isc *importStatusCollector) FQName() string {
	return metricController
}

func pushSuccessCounts(scheduled string, counts ImportSuccessCounts, ch chan<- prometheus.Metric) {
	for registry, count := range counts {
		ch <- prometheus.MustNewConstMetric(
			successCountDesc,
			prometheus.CounterValue,
			float64(count),
			scheduled,
			registry)
	}
}

func pushErrorCounts(scheduled string, counts ImportErrorCounts, ch chan<- prometheus.Metric) {
	for info, count := range counts {
		ch <- prometheus.MustNewConstMetric(
			errorCountDesc,
			prometheus.CounterValue,
			float64(count),
			scheduled,
			info.Registry,
			info.Reason)
	}
}

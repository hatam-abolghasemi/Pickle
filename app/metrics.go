package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	rtmetrics "runtime/metrics"
	"sync/atomic"
	"time"
)

// metrics is a tiny Prometheus text exporter; no client library needed.
type metrics struct {
	cluster string
	started int64

	backfillTypesTotal atomic.Int64
	backfillTypesDone  atomic.Int64
	backfillComplete   atomic.Int64

	objectsTracked atomic.Int64
	written        atomic.Int64
	deleted        atomic.Int64

	commits       atomic.Int64
	pushFailures  atomic.Int64
	pushConflicts atomic.Int64
	lastPush      atomic.Int64

	watchReconnects    atomic.Int64
	resyncs            atomic.Int64
	resyncListFailures atomic.Int64

	resourcesWatched   atomic.Int64
	resourcesForbidden atomic.Int64

	pushedBytes    atomic.Int64
	changesIgnored atomic.Int64
	oldestPending  atomic.Pointer[func() time.Time]
	jar            *jarStats

	secretEncryption      atomic.Int64
	secretsEncrypted      atomic.Int64
	secretEncryptFailures atomic.Int64
}

func newMetrics(cluster string) *metrics {
	return &metrics{cluster: cluster, started: time.Now().Unix(), jar: newJarStats(defaultTopObjects)}
}

func (m *metrics) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	g := func(name, help, typ string, v int64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s{cluster=%q} %d\n", name, help, name, typ, name, m.cluster, v)
	}
	fmt.Fprintf(w, "# HELP pickle_build_info Version pickle was built as.\n# TYPE pickle_build_info gauge\npickle_build_info{cluster=%q,version=%q,goversion=%q} 1\n", m.cluster, version, runtime.Version())
	g("pickle_start_time_seconds", "Unix time pickle started.", "gauge", m.started)
	g("pickle_backfill_types_total", "Resource types to backfill.", "gauge", m.backfillTypesTotal.Load())
	g("pickle_backfill_types_done", "Resource types backfilled so far.", "gauge", m.backfillTypesDone.Load())
	g("pickle_backfill_complete", "1 once the initial backfill has finished.", "gauge", m.backfillComplete.Load())
	g("pickle_objects_tracked", "Objects currently mirrored in the repo.", "gauge", m.objectsTracked.Load())
	g("pickle_objects_written_total", "Object files written (created or changed).", "counter", m.written.Load())
	g("pickle_objects_deleted_total", "Object files removed.", "counter", m.deleted.Load())
	g("pickle_commits_total", "Commits pushed.", "counter", m.commits.Load())
	g("pickle_push_failures_total", "Failed fetch/commit/push cycles.", "counter", m.pushFailures.Load())
	g("pickle_push_conflicts_total", "Pushes that found another cluster had pushed first, and went again on top of it.", "counter", m.pushConflicts.Load())
	g("pickle_last_push_timestamp_seconds", "Unix time of the last successful push.", "gauge", m.lastPush.Load())
	g("pickle_pushed_bytes_total", "Bytes of Git data sent; the server stores less once it repacks.", "counter", m.pushedBytes.Load())
	g("pickle_changes_ignored_total", "Changes not written because only fields in PICKLE_IGNORE_CHANGES changed.", "counter", m.changesIgnored.Load())
	var pending int64
	if f := m.oldestPending.Load(); f != nil {
		if t := (*f)(); !t.IsZero() {
			pending = int64(time.Since(t).Seconds())
		}
	}
	g("pickle_oldest_pending_change_seconds", "Age of the oldest change seen but not in Git yet; 0 when Git holds everything.", "gauge", pending)
	m.jar.write(w, m.cluster)
	g("pickle_watch_reconnects_total", "Watch streams reopened (normal, every 30-60 minutes per type).", "counter", m.watchReconnects.Load())
	g("pickle_resyncs_total", "Full relists of a type after its watch expired (410 Gone) or kept failing with the same error.", "counter", m.resyncs.Load())
	g("pickle_resync_list_failures_total", "Relist attempts that failed and were retried; rising means a type can't be listed and isn't mirrored.", "counter", m.resyncListFailures.Load())
	g("pickle_resources_watched", "Resource types being watched.", "gauge", m.resourcesWatched.Load())
	g("pickle_resources_forbidden", "Discovered resource types pickle cannot read (listed in _unreadable.txt).", "gauge", m.resourcesForbidden.Load())
	g("pickle_secret_encryption_enabled", "1 when Secret values are encrypted (encryption-cert is set).", "gauge", m.secretEncryption.Load())
	g("pickle_secret_values_encrypted_total", "Secret values encrypted; unchanged values keep their line and are not counted.", "counter", m.secretsEncrypted.Load())
	g("pickle_secret_encryption_failures_total", "Secret values that could not be encrypted and were written masked.", "counter", m.secretEncryptFailures.Load())

	samples := []rtmetrics.Sample{
		{Name: "/gc/heap/live:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/sched/goroutines:goroutines"},
	}
	rtmetrics.Read(samples)
	u := func(i int) int64 {
		if samples[i].Value.Kind() != rtmetrics.KindUint64 {
			return 0
		}
		return int64(samples[i].Value.Uint64())
	}
	g("pickle_go_heap_live_bytes", "Heap memory in use by live objects after the last GC.", "gauge", u(0))
	g("pickle_go_memory_mapped_bytes", "Memory mapped by the Go runtime, including memory released back to the OS.", "gauge", u(1))
	g("pickle_go_memory_released_bytes", "Memory the Go runtime has returned to the OS.", "gauge", u(2))
	g("pickle_go_goroutines", "Live goroutines (about one per watched type).", "gauge", u(3))
}

func serveMetrics(addr string, m *metrics) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) { m.write(w) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	srv := &http.Server{
		Addr: addr, Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 8 << 10,
	}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("metrics server", "err", err)
	}
}

package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	tako "github.com/gsandoval/tako"
	"github.com/gsandoval/tako/internal/hooks"
	"github.com/gsandoval/tako/internal/trace"
	"github.com/gsandoval/tako/pkg/backends"
	"github.com/gsandoval/tako/pkg/backends/local"
)

var (
	workerMu    sync.Mutex
	workerNames = map[string]string{} // queue → worker var name, for console lines
)

// RegisterWorker binds a tako.Worker handler to its queue on the wired
// backend. Generated mains call it once per worker at startup.
func RegisterWorker(name string, h tako.Handler) {
	kind, queue, invoke := hooks.HandlerInfo(h)
	if kind != "worker" {
		panic(fmt.Sprintf("tako: RegisterWorker(%s): handler is %q, not a worker", name, kind))
	}
	fn, ok := invoke.(func(tako.Ctx, []byte) error)
	if !ok || hooks.Queue == nil {
		panic("tako: RegisterWorker before Boot")
	}
	workerMu.Lock()
	workerNames[queue] = name
	workerMu.Unlock()
	recordAsyncHandler(name, fn)
	hooks.Queue.Consume(queue, func(ctx context.Context, payload []byte) error {
		ctx, _, finish := trace.StartRoot(ctx, "worker", name, os.Getenv("TAKO_SERVICE"), "", "", "")
		ctx = pinFlagsOnCtx(ctx)
		wctx := &requestCtx{Context: ctx, log: slog.Default().With("worker", name)}
		err := fn(wctx, payload)
		finish(0, err)
		return err
	})
}

// RegisterSubscriber binds a tako.Subscribe handler to its event source —
// a topic or a bucket's Uploaded event — on the wired backend. Generated
// mains call it once per subscriber at startup; subscribers of one source
// deliver independently.
func RegisterSubscriber(name string, h tako.Handler) {
	kind, source, invoke := hooks.HandlerInfo(h)
	if kind != "subscribe" {
		panic(fmt.Sprintf("tako: RegisterSubscriber(%s): handler is %q, not a subscriber", name, kind))
	}
	fn, ok := invoke.(func(tako.Ctx, []byte) error)
	if !ok || hooks.Topic == nil {
		panic("tako: RegisterSubscriber before Boot")
	}
	recordAsyncHandler(name, fn)
	hooks.Topic.Subscribe(source, name, func(ctx context.Context, payload []byte) error {
		ctx, _, finish := trace.StartRoot(ctx, "subscribe", name, os.Getenv("TAKO_SERVICE"), "", "", "")
		ctx = pinFlagsOnCtx(ctx)
		sctx := &requestCtx{Context: ctx, log: slog.Default().With("subscriber", name)}
		err := fn(sctx, payload)
		finish(0, err)
		return err
	})
}

// consumerName resolves the console name for one delivery: the subscriber
// name topics carry, or the queue's registered worker.
func consumerName(source, consumer string) string {
	if consumer != "" {
		return consumer
	}
	workerMu.Lock()
	defer workerMu.Unlock()
	if n := workerNames[source]; n != "" {
		return n
	}
	return "worker"
}

// attachChaosConsole narrates chaos injections: at-least-once must be
// seen to be believed.
func attachChaosConsole(d *local.QueueDispatcher) {
	d.OnChaos(func(source, consumer, action string) {
		who := consumerName(source, consumer)
		switch action {
		case "duplicate":
			fmt.Printf("☢ chaos %s: delivering to %s twice\n", source, who)
		case "redeliver":
			fmt.Printf("☢ chaos %s: delivering to %s again after ack\n", source, who)
		}
	})
}

// attachMetricsConsole renders recordings as 📈 lines: metrics are logs
// locally, but the dev console keeps the running totals visible. Built-in
// HTTP framework metrics (requests, request_ms) are suppressed by default
// since logRequest already prints every HTTP call; opt in with TAKO_DEV_METRICS=1.
func attachMetricsConsole(m *local.MetricsLog) {
	showHTTP := os.Getenv("TAKO_DEV_METRICS") == "1"
	m.OnMetricWithLabels(func(kind, name string, labels map[string]string, value float64, total int64) {
		if !showHTTP && (name == RequestsMetric || name == LatencyMetric) {
			return
		}
		lbl := local.FormatMetricLabels(labels)
		switch kind {
		case "counter":
			fmt.Printf("📈 %s%s %+d (total %d)\n", name, lbl, int64(value), total)
		case "histogram":
			fmt.Printf("📈 %s%s %g (n=%d)\n", name, lbl, value, total)
		}
	})
}

// attachQueueConsole narrates delivery on the dev console: ⚙ per attempt
// and ack, ✗ per dead letter — the local async story stays visible.
func attachQueueConsole(d *local.QueueDispatcher, dataDir string) {
	d.OnAck(func(source, consumer string, took time.Duration) {
		fmt.Printf("⚙ %s → %s ok (%s)\n", source, consumerName(source, consumer), took.Round(time.Millisecond))
	})
	d.OnDelayed(func(queue string, delay time.Duration) {
		fmt.Printf("⚙ %s: message delayed %s\n", queue, delay)
	})
	d.OnAttempt(func(source, consumer string, attempt, max int, err error, retryIn time.Duration) {
		fmt.Printf("⚙ %s → %s attempt %d/%d failed: %v — retrying in %s\n",
			source, consumerName(source, consumer), attempt, max, err, retryIn)
	})
	d.OnDeadLetter(func(dl backends.DeadLetter) {
		who := consumerName(dl.Queue, dl.Subscriber)
		if dl.Permanent {
			fmt.Fprintf(os.Stdout, "✗ dead-letter %s: %s permanent failure: %s\n",
				dl.Queue, who, dl.LastError)
		} else {
			fmt.Fprintf(os.Stdout, "✗ dead-letter %s: %s gave up after %d attempts: %s\n",
				dl.Queue, who, dl.Attempts, dl.LastError)
		}
		if dl.Subscriber != "" {
			fmt.Printf("  payload → %s/deadletter/%s/%s/\n", dataDir, dl.Queue, dl.Subscriber)
		} else {
			fmt.Printf("  payload → %s/deadletter/%s/\n", dataDir, dl.Queue)
		}
	})
}

// RegisterTestMux hands the runtime the handler this app's generated
// test harness builds (AB2). The generated file's init calls it;
// tako.NewTestApp(t).Handler() reads it back.
//
// It exists in pkg/runtime rather than in the SDK because the harness
// already imports this package for every mount it makes, and because a
// registration function is not something an app should be typing.
func RegisterTestMux(build func() http.Handler) { hooks.TestMux = build }

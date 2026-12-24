package analyzer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCfireAnalyzerParsesAlertConditionsAndChannels(t *testing.T) {
	tmpDir := t.TempDir()
	cfCode := `package storefront

import "core:tako"

type PaidMsg struct {
	id: str ` + "`json:\"id\"`" + `
}

type ConfirmMsg struct {
	id: str ` + "`json:\"id\"`" + `
}

pub Oncall := tako.alert_email("ops@batchissued.com")
pub OrderPaidTopic := tako.topic[PaidMsg]("order-paid")
pub PodConfirmDurable := tako.queue[ConfirmMsg]("pod-confirm-durable")
pub PodIncidents := tako.counter("pod-incidents")

pub StripeWebhook := tako.webhook("/webhooks/stripe", handle_stripe)
pub DispatchPODDrafts := tako.subscribe(OrderPaidTopic, handle_dispatch)
pub ConfirmPODDurable := tako.worker(PodConfirmDurable, handle_confirm)
pub ReconcileOrders := tako.cron("every 15m", handle_reconcile)

pub AlertStripeErrors := tako.alert("requests_erroring(StripeWebhook, 0.01)", Oncall)
pub AlertDispatchDLQ := tako.alert("queue_backlogged(DispatchPODDrafts, 1, dead_letters=true, for=120s)", Oncall)
pub AlertConfirmDurableDLQ := tako.alert("queue_backlogged(PodConfirmDurable, 1, dead_letters=true, for=120s)", Oncall)
pub AlertReconcileMissed := tako.alert("cron_missed(ReconcileOrders)", Oncall)
pub AlertReconcileFailed := tako.alert("cron_failed(ReconcileOrders, 1)", Oncall)
pub AlertPodIncidents := tako.alert("when_at_least(PodIncidents.count(), 1, every=300s)", Oncall)

fn handle_stripe(ctx: tako.Ctx, req: tako.WebhookReq) -> tako.WebhookRes! {
	return tako.WebhookRes{}
}

fn handle_dispatch(ctx: tako.Ctx, msg: PaidMsg) -> void! {
	return
}

fn handle_confirm(ctx: tako.Ctx, msg: ConfirmMsg) -> void! {
	return
}

fn handle_reconcile(ctx: tako.Ctx) -> void! {
	return
}
`
	if err := os.WriteFile(filepath.Join(tmpDir, "app.cf"), []byte(cfCode), 0o644); err != nil {
		t.Fatal(err)
	}

	g, err := Analyze(Config{Dir: tmpDir})
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}

	alerts := map[string]Resource{}
	for _, r := range g.Resources {
		if r.Kind == "alert" {
			alerts[r.Name] = r
		}
	}
	if len(alerts) != 6 {
		t.Fatalf("alerts count = %d, want 6", len(alerts))
	}

	for name, r := range alerts {
		if r.Alert == nil {
			t.Fatalf("%s: Alert is nil", name)
		}
		if len(r.Channels) != 1 || r.Channels[0] != "storefront.Oncall" {
			t.Fatalf("%s: Channels = %v, want [storefront.Oncall]", name, r.Channels)
		}
	}

	if a := alerts["AlertStripeErrors"].Alert; a.Ctor != "RequestsErroring" || a.Op != "above" || a.Reading != "error_rate" || a.SubjectKind != "route" || a.SubjectName != "/webhooks/stripe" || a.SubjectVar != "StripeWebhook" || a.Threshold != 0.01 {
		t.Fatalf("AlertStripeErrors unexpected: %+v", a)
	}
	if a := alerts["AlertDispatchDLQ"].Alert; a.Ctor != "QueueBacklogged" || a.Op != "atleast" || a.Reading != "queue_depth" || a.SubjectKind != "subscriber" || a.SubjectVar != "DispatchPODDrafts" || a.On != "dead" || a.ForSeconds != 120 || a.Threshold != 1 {
		t.Fatalf("AlertDispatchDLQ unexpected: %+v", a)
	}
	if a := alerts["AlertConfirmDurableDLQ"].Alert; a.Ctor != "QueueBacklogged" || a.SubjectKind != "queue" || a.SubjectName != "pod-confirm-durable" || a.On != "dead" || a.ForSeconds != 120 {
		t.Fatalf("AlertConfirmDurableDLQ unexpected: %+v", a)
	}
	if a := alerts["AlertReconcileMissed"].Alert; a.Ctor != "CronMissed" || a.Op != "absent" || a.Reading != "cron_missed" || a.SubjectKind != "cron" || a.SubjectVar != "ReconcileOrders" {
		t.Fatalf("AlertReconcileMissed unexpected: %+v", a)
	}
	if a := alerts["AlertReconcileFailed"].Alert; a.Ctor != "CronFailed" || a.Op != "atleast" || a.Reading != "cron_failed" || a.SubjectKind != "cron" || a.SubjectVar != "ReconcileOrders" || a.Threshold != 1 {
		t.Fatalf("AlertReconcileFailed unexpected: %+v", a)
	}
	if a := alerts["AlertPodIncidents"].Alert; a.Ctor != "WhenAtLeast" || a.Op != "atleast" || a.Reading != "count" || a.SubjectKind != "counter" || a.SubjectName != "pod-incidents" || a.EverySeconds != 300 || a.Threshold != 1 {
		t.Fatalf("AlertPodIncidents unexpected: %+v", a)
	}
}

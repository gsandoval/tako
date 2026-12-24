package provision

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gsandoval/tako/pkg/analyzer"
)

func TestCfireAlertsCompileIntoDesiredObjects(t *testing.T) {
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
	tg, err := analyzer.Analyze(analyzer.Config{Dir: tmpDir})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	images := map[string]string{}
	for _, svc := range tg.Services {
		images[svc.Name] = "us-central1-docker.pkg.dev/test-proj/tako/" + svc.Name + "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	}
	desired, err := Desired(tg, Config{
		Project:       "test-proj",
		ProjectNumber: "123456",
		Region:        "us-central1",
		App:           tg.Module,
		Env:           DefaultEnv,
	}, images)
	if err != nil {
		t.Fatalf("Desired: %v", err)
	}
	var policies int
	for _, obj := range desired {
		if obj.Kind == KindAlertPolicy {
			policies++
		}
	}
	if policies != 6 {
		t.Fatalf("desired alert policies = %d, want 6", policies)
	}
}

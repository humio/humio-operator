// Package controller_test verifies WebhookSetupReconciler behaviour.
package controller_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/humio/humio-operator/internal/controller"
)

var testGVKs = []schema.GroupVersionKind{
	{Group: "core.humio.com", Version: "v1alpha1", Kind: "HumioScheduledSearch"},
}

// TestCreateValidatingWebhookConfiguration_noDuplicatesOnRepeatedCall verifies
// that calling CreateValidatingWebhookConfiguration twice does not accumulate
// duplicate webhooks.
//
// If the `webhooks` slice is shared between calls, the Nth call returns N x len(gvks) webhooks
// with duplicate names, and the API server rejects them.
func TestCreateValidatingWebhookConfiguration_noDuplicatesOnRepeatedCall(t *testing.T) {
	provider := &controller.URLBasedValidatingWebhookProvider{
		WebhookPort: 9443,
		WebhookHost: "localhost",
	}

	_ = provider.CreateValidatingWebhookConfiguration("default", "humio", []byte("ca"), testGVKs)
	second := provider.CreateValidatingWebhookConfiguration("default", "humio", []byte("ca"), testGVKs)

	wantWebhooks := len(testGVKs)
	if got := len(second.Webhooks); got != wantWebhooks {
		t.Errorf("Webhooks count after second call = %d, want %d (duplicate accumulation bug)", got, wantWebhooks)
	}
}

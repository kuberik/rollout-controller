package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

func TestPreviousBakeMessage(t *testing.T) {
	got := previousBakeMessage(rolloutv1alpha1.BakeStatusCancelled, "1.2.3")
	want := "Previous deployment was superseded by version 1.2.3. Health check failures will not fail this deployment."
	if got != want {
		t.Fatalf("cancelled: got %q want %q", got, want)
	}
	if got := previousBakeMessage(rolloutv1alpha1.BakeStatusFailed, "1.2.3"); got != "Previous deployment failed. Health check failures will not fail this deployment." {
		t.Fatalf("failed: got %q", got)
	}
}

func TestRefreshReadyMessageOnBakeStart(t *testing.T) {
	r := &rolloutv1alpha1.Rollout{}
	r.Status.Conditions = []metav1.Condition{{
		Type: rolloutv1alpha1.RolloutReady, Status: metav1.ConditionTrue, Reason: "RolloutSucceeded",
		Message: "Release deployed successfully. " + readyWaitingForBakeSummary,
	}}
	refreshReadyMessageOnBakeStart(r)
	if got, want := r.Status.Conditions[0].Message, "Release deployed successfully. Bake started, monitoring for errors"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// other reasons untouched
	r.Status.Conditions[0].Reason = "BakeTimeFailed"
	r.Status.Conditions[0].Message = "x " + readyWaitingForBakeSummary
	refreshReadyMessageOnBakeStart(r)
	if r.Status.Conditions[0].Message != "x "+readyWaitingForBakeSummary {
		t.Fatal("modified unrelated condition")
	}
}

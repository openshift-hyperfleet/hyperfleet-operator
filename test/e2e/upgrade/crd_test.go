// Copyright 2026. Licensed under the Apache License, Version 2.0.

package upgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const testRegistrationList = "ManagementClusterRegistrationList"

func testCRDVersion(name string, served, storage bool) map[string]any {
	return map[string]any{fieldName: name, "served": served, "storage": storage}
}

func testCRD(name string, uid types.UID) *unstructured.Unstructured {
	crd := object(crdResource.GroupVersion().String(), crdKind, name, "", map[string]any{
		"versions": []any{testCRDVersion(hfcResource.Version, true, true)}})
	crd.SetUID(uid)
	crd.SetResourceVersion("21")
	return crd
}

func TestCleanupListsRegistrationsThroughServedVersion(t *testing.T) {
	regs := crdInstances[registrationCRD]
	const beta = "v1beta1"
	for _, tc := range []struct {
		name        string
		versions    []any
		wantVersion string
	}{
		{"prefer served storage version", []any{
			testCRDVersion(regs.Version, true, false), testCRDVersion(beta, true, true),
		}, beta},
		{"use first served version when storage is unserved", []any{
			testCRDVersion(regs.Version, false, true), testCRDVersion("v1", true, false), testCRDVersion(beta, true, false),
		}, "v1"},
		{"no served version", []any{testCRDVersion(regs.Version, false, true)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crd := testCRD(registrationCRD, "original")
			crd.Object[fieldSpec].(map[string]any)["versions"] = tc.versions
			objects := []runtime.Object{crd}
			listKinds := map[schema.GroupVersionResource]string{regs: testRegistrationList}
			wantErr := "CRD has no served version"
			if tc.wantVersion != "" {
				instances := regs
				instances.Version = tc.wantVersion
				listKinds[instances] = testRegistrationList
				reg := object(instances.GroupVersion().String(), "ManagementClusterRegistration", "keep-me", "", nil)
				objects = append(objects, reg)
				wantErr = "remaining instances"
			}
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
			h := fakeHarness(t)
			h.clients.dynamic = client
			h.state.CRDs = map[string]crdReceipt{registrationCRD: {UID: crd.GetUID()}}
			if err := h.cleanupCRD(t.Context(), registrationCRD); err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("expected cleanup to report %q, got %v", wantErr, err)
			}
			for _, a := range client.Actions() {
				if a.Matches("list", regs.Resource) && (tc.wantVersion == "" || a.GetResource().Version != tc.wantVersion) {
					t.Fatalf("unexpected list through %s", a.GetResource())
				}
			}
			assertNoDeletes(t, h)
		})
	}
}

func TestCleanupKeepsInFlightPlanUntilLateObjectsAreRecorded(t *testing.T) {
	h, plan := csvApprovalHarness(t)
	ctx := t.Context()
	dyn := h.clients.dynamic.(*dynamicfake.FakeDynamicClient)
	if _, err := h.approve(ctx, h.pair.To, ""); err != nil {
		t.Fatal(err)
	}
	plan, err := h.resource(planResource).Get(ctx, plan.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.config.Timeout = 30 * time.Millisecond
	if err = h.cleanup(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cleanup must retain the active plan while its objects are absent: %v", err)
	}
	assertNoDeletes(t, h)
	h.state = savedReceipt(t, h)
	h.config.Timeout = time.Second
	crd := testCRD(hfcCRD, "late-crd")
	csv := object(olmAPIVersion, csvKind, h.state.CSVs[0], testNamespace, nil)
	csv.SetUID("created-csv-uid")
	csv.SetResourceVersion("11")
	replayCSVCreation(t, h, watch.Event{Type: watch.Added, Object: csv})
	dyn.PrependWatchReactor(crdResource.Resource, func(clienttesting.Action) (bool, watch.Interface, error) {
		stream := watch.NewRaceFreeFake()
		stream.Add(crd)
		return true, stream, nil
	})
	// Let OLM finish immediately *after* cleanup's first absent CRD read.
	arrived := false
	dyn.PrependReactor("get", crdResource.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		if arrived {
			return false, nil, nil
		}
		arrived = true
		commitCSVApproval(t, h, plan)
		if err := dyn.Tracker().Create(crdResource, crd, ""); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewNotFound(crdResource.GroupResource(), hfcCRD)
	})
	dyn.PrependReactor(testDeleteVerb, "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		state := savedReceipt(t, h)
		if state.CRDs[hfcCRD].UID != crd.GetUID() || state.CSVUIDs[csv.GetName()] != csv.GetUID() {
			t.Fatal("cleanup deleted OLM evidence before saving both original UIDs")
		}
		return false, nil, nil
	})
	if err = h.cleanup(ctx); err != nil || !savedReceipt(t, h).Cleaned {
		t.Fatal("cleanup did not recover the late resources on retry", err)
	}
}

func TestPrepareRejectsTargetOnlyPreexistingCRD(t *testing.T) {
	h := fakeHarness(t, testCRD(registrationCRD, "foreign"))
	h.pair = testPair(t)
	setOwnedCRDs(&h.pair.To, registrationCRD, hfcCRD)
	kube := h.clients.kube.(*kubefake.Clientset)
	leases := kube.CoordinationV1().Leases(systemNamespace)
	if err := leases.Delete(t.Context(), lockName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	kube.ClearActions()
	if err := h.prepare(t.Context(), nil); err == nil || !strings.Contains(err.Error(), registrationCRD) {
		t.Fatal("expected preflight to reject the target-only CRD", err)
	}
	for _, action := range kube.Actions() {
		if action.Matches("create", testNamespaceResource) {
			t.Fatal("preflight created a namespace")
		}
	}
	assertNoDeletes(t, h)
}

func TestPrepareReportsFailedCRDRead(t *testing.T) {
	h := fakeHarness(t)
	h.pair = testPair(t)
	setOwnedCRDs(&h.pair.To, hfcCRD, registrationCRD)
	leases := h.clients.kube.CoordinationV1().Leases(systemNamespace)
	if err := leases.Delete(t.Context(), lockName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	dyn := h.clients.dynamic.(*dynamicfake.FakeDynamicClient)
	dyn.PrependReactor("get", crdResource.Resource, func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.GetAction).GetName() != registrationCRD {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(crdResource.GroupResource(), "", errors.New("access denied"))
	})
	err := h.prepare(t.Context(), nil)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), registrationCRD) {
		t.Fatalf("expected the denied CRD read to identify %s and preserve Forbidden, got %v", registrationCRD, err)
	}
}

func TestUpgradeRetainsOriginalSingletonWithTwoOwnedCRDs(t *testing.T) {
	h, _ := healthyAPIHarness(t)
	setOwnedCRDs(&h.pair.To, hfcCRD, registrationCRD)
	if _, err := h.healthy(t.Context(), h.pair.To, h.config.Scenario.To); err != nil {
		t.Fatal("original singleton failed target convergence", err)
	}
	configs := h.clients.dynamic.Resource(hfcResource)
	cr, err := configs.Get(t.Context(), hfcName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cr.SetUID("replacement-singleton")
	if _, err = configs.Update(t.Context(), cr, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = h.healthy(t.Context(), h.pair.To, h.config.Scenario.To); err == nil ||
		!strings.Contains(err.Error(), "HyperFleetConfig was replaced") {
		t.Fatal("target convergence accepted a replacement singleton", err)
	}
}

// Model an established single-CRD baseline followed by approval of a two-CRD
// target. OLM can create the new CRD before it creates the target CSV.
func TestUpgradeRecoversTargetOnlyCRDBeforeCSVInstallation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   operatorsv1alpha1.StepStatus
		replaced bool
		wantErr  bool
	}{
		{"created", operatorsv1alpha1.StepStatusCreated, false, false},
		{"waiting for API", operatorsv1alpha1.StepStatusWaitingForAPI, false, false},
		{"OLM found existing CRD", operatorsv1alpha1.StepStatusPresent, false, true},
		{"replaced before capture", operatorsv1alpha1.StepStatusCreated, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkInterruptedCRDInstall(t, tc.status, tc.replaced, tc.wantErr) })
	}
}

func registrationUpgradeHarness(t *testing.T) (*harness, *unstructured.Unstructured) {
	t.Helper()
	h, plan := csvApprovalHarness(t)
	setOwnedCRDs(&h.pair.To, registrationCRD, hfcCRD)
	ctx := t.Context()
	baseline := testCRD(hfcCRD, "baseline-crd-uid")
	if _, err := h.clients.dynamic.Resource(crdResource).Create(ctx, baseline, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.state.CRDs = map[string]crdReceipt{hfcCRD: {UID: baseline.GetUID(), CSV: h.pair.From.CSV.Name}}
	status := plan.Object["status"].(map[string]any)
	registrationStep := testPlanStep(crdKind, registrationCRD, crdResource.Group, testNamespace)
	status["plan"] = append(status["plan"].([]any), registrationStep)
	updated, err := h.resource(planResource).Update(ctx, plan, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return h, updated
}

func TestApprovalRefusesPreexistingRegistrationCRD(t *testing.T) {
	h, _ := registrationUpgradeHarness(t)
	dyn := h.clients.dynamic.(*dynamicfake.FakeDynamicClient)
	ctx := t.Context()
	foreign := testCRD(registrationCRD, "foreign")
	if _, err := dyn.Resource(crdResource).Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := h.approve(ctx, h.pair.To, "initial-plan")
	if err == nil || !strings.Contains(err.Error(), registrationCRD+" must be absent") {
		t.Fatalf("expected approval to reject the existing registration CRD, got %v", err)
	}
	for _, a := range dyn.Actions() {
		if a.Matches("patch", planResource.Resource) {
			t.Fatal("attempted to approve the InstallPlan despite the existing registration CRD")
		}
	}
	if _, recorded := h.state.CRDs[registrationCRD]; recorded || len(h.state.CSVApprovals) != 0 {
		t.Fatal("recorded an approval intent or adopted the existing registration CRD")
	}
}

func checkInterruptedCRDInstall(t *testing.T, stepStatus operatorsv1alpha1.StepStatus, replaced, wantErr bool) {
	t.Helper()
	h, plan := registrationUpgradeHarness(t)
	ctx := t.Context()
	dyn := h.clients.dynamic.(*dynamicfake.FakeDynamicClient)
	baseline := h.state.CRDs[hfcCRD]
	config := object(hfcResource.GroupVersion().String(), "HyperFleetConfig", hfcName, "", nil)
	config.SetUID("singleton-uid")
	if _, err := dyn.Resource(hfcResource).Create(ctx, config, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.state.HFCUID = config.GetUID()
	if _, err := h.approve(ctx, h.pair.To, "initial-plan"); err != nil {
		t.Fatal(err)
	}
	state := savedReceipt(t, h)
	newCRD := state.CRDs[registrationCRD]
	if newCRD.CSV != h.pair.To.CSV.Name || newCRD.ResourceVersion != "20" || newCRD.UID != "" ||
		state.CRDs[hfcCRD] != baseline {
		t.Fatal("target approval did not preserve baseline identity and checkpoint the new CRD", state.CRDs)
	}
	plan, err := h.resource(planResource).Get(ctx, plan.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// OLM stopped partway through this plan, before creating its CSV.
	plan.Object["status"].(map[string]any)[fieldPhase] = string(operatorsv1alpha1.InstallPlanPhaseFailed)
	findTestPlanStep(t, plan, crdKind, registrationCRD)["status"] = string(stepStatus)
	if _, err = h.resource(planResource).Update(ctx, plan, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	created := testCRD(registrationCRD, "registration-crd-uid")
	if _, err = dyn.Resource(crdResource).Create(ctx, created, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if replaced {
		replacement := testCRD(registrationCRD, "replacement-uid")
		if _, err = dyn.Resource(crdResource).Update(ctx, replacement, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	dyn.PrependWatchReactor(crdResource.Resource, func(a clienttesting.Action) (bool, watch.Interface, error) {
		w := a.(clienttesting.WatchAction).GetWatchRestrictions()
		if a.GetNamespace() != "" || w.ResourceVersion != "20" || w.Fields.String() != "metadata.name="+registrationCRD {
			return true, nil, errors.New("incorrect cluster CRD checkpoint")
		}
		stream := watch.NewRaceFreeFake()
		stream.Add(created)
		return true, stream, nil
	})
	current, err := dyn.Resource(hfcResource).Get(ctx, hfcName, metav1.GetOptions{})
	if err != nil || current.GetUID() != state.HFCUID {
		t.Fatal("target approval lost the original singleton", err)
	}
	// Resume entirely from disk, as the Prow post step would.
	h.state, h.pair, h.subscriptionUID = state, releasePair{}, ""
	err = h.cleanup(ctx)
	if wantErr {
		if err == nil || savedReceipt(t, h).CRDs[registrationCRD].UID != "" {
			t.Fatal("cleanup adopted an unproven CRD")
		}
		if _, err = dyn.Resource(crdResource).Get(ctx, registrationCRD, metav1.GetOptions{}); err != nil {
			t.Fatal("unproven CRD was deleted", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if s := savedReceipt(t, h); !s.Cleaned || s.CRDs[registrationCRD].UID != created.GetUID() {
		t.Fatal("cleanup did not persist the recovered registration CRD identity")
	}
	for _, name := range []string{hfcCRD, registrationCRD} {
		if _, err = dyn.Resource(crdResource).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("CRD %s survived cleanup: %v", name, err)
		}
	}
	assertDeletesCarryUIDPreconditions(t, h)
}

func TestCleanupPreservesRegistration(t *testing.T) {
	for _, mode := range []string{"changed CRD UID", "remaining registration", "list unavailable", "unknown CRD"} {
		t.Run(mode, func(t *testing.T) {
			crd := testCRD(registrationCRD, "original")
			h := fakeHarness(t, crd)
			h.state.CRDs = map[string]crdReceipt{registrationCRD: {UID: crd.GetUID()}}
			dyn := h.clients.dynamic.(*dynamicfake.FakeDynamicClient)
			instance := crdInstances[registrationCRD]
			switch mode {
			case "changed CRD UID":
				h.state.CRDs[registrationCRD] = crdReceipt{UID: "different-uid"}
			case "remaining registration":
				reg := object(instance.GroupVersion().String(), "ManagementClusterRegistration", "keep-me", "", nil)
				if _, err := dyn.Resource(instance).Create(t.Context(), reg, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			case "list unavailable":
				dyn.PrependReactor("list", instance.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewNotFound(instance.GroupResource(), "")
				})
			case "unknown CRD":
				h.state.CRDs["unknown.example.org"] = crdReceipt{UID: "foreign"}
			}
			if err := h.cleanup(t.Context()); err == nil || h.state.Cleaned {
				t.Fatal("cleanup accepted unsafe deletion")
			}
			assertNoDeletes(t, h)
		})
	}
}

func TestLegacyReceiptLimitsCleanupToRecordedHFCDefinition(t *testing.T) {
	for _, tc := range []struct {
		name    string
		uid     types.UID
		present bool
	}{
		{"known CRD", "legacy", true},
		{"unidentified CRD", "", true},
		{"absent CRD", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h, plan := csvApprovalHarness(t)
			if err := h.recordApproval(ctx, plan, h.pair.To); err != nil {
				t.Fatal(err)
			}
			csv := commitCSVApproval(t, h, plan)
			h.state.CRDs, h.state.CRDUID = nil, tc.uid
			if err := h.recordCSVUID(csv); err != nil {
				t.Fatal(err)
			}
			h.state = savedReceipt(t, h)
			dyn := h.clients.dynamic.(*dynamicfake.FakeDynamicClient)
			crds := dyn.Resource(crdResource)
			if tc.present {
				if _, err := crds.Create(ctx, testCRD(hfcCRD, "legacy"), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := crds.Create(ctx, testCRD(registrationCRD, "foreign"), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			unidentified := tc.present && tc.uid == ""
			err := h.cleanup(ctx)
			if (err != nil) != unidentified {
				t.Fatalf("legacy cleanup error = %v, unidentified CRD = %t", err, unidentified)
			}
			if unidentified && (!strings.Contains(err.Error(), hfcCRD) || !strings.Contains(err.Error(), "legacy")) {
				t.Fatal("cleanup did not report the unidentified legacy CRD", err)
			}
			namespaces := h.clients.kube.CoreV1().Namespaces()
			if _, err = namespaces.Get(ctx, testNamespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatal("test namespace survived legacy cleanup", err)
			}
			for gvr, name := range map[schema.GroupVersionResource]string{
				subResource: subscriptionName, planResource: plan.GetName(), csvResource: csv.GetName(),
			} {
				if _, err = dyn.Tracker().Get(gvr, testNamespace, name); !apierrors.IsNotFound(err) {
					t.Fatalf("%s %s survived legacy cleanup: %v", gvr.Resource, name, err)
				}
			}
			if _, err = crds.Get(ctx, registrationCRD, metav1.GetOptions{}); err != nil {
				t.Fatal("legacy cleanup removed the registration CRD", err)
			}
			_, err = crds.Get(ctx, hfcCRD, metav1.GetOptions{})
			if unidentified {
				if err != nil || savedReceipt(t, h).Cleaned {
					t.Fatal("cleanup removed or marked the unidentified CRD clean", err)
				}
				if err = dyn.Tracker().Delete(crdResource, "", hfcCRD); err != nil {
					t.Fatal(err)
				}
				h.state = savedReceipt(t, h)
				if err = h.cleanup(ctx); err != nil {
					t.Fatal("could not retry cleanup after the unidentified CRD was removed", err)
				}
			} else if !apierrors.IsNotFound(err) {
				t.Fatal("expected the legacy definition to be absent", err)
			}
			leases := h.clients.kube.CoordinationV1().Leases(systemNamespace)
			_, err = leases.Get(ctx, lockName, metav1.GetOptions{})
			if !apierrors.IsNotFound(err) || !savedReceipt(t, h).Cleaned {
				t.Fatal("completed cleanup still holds the lease or an incomplete receipt", err)
			}
			assertDeletesCarryUIDPreconditions(t, h)
		})
	}
}

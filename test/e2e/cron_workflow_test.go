/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:golint,revive
	. "github.com/onsi/gomega"    //nolint:golint,revive
	gomegatypes "github.com/onsi/gomega/types"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/devzero-inc/zxporter/internal/collector"
)

// Drives the CronWorkflow and Workflow collectors against the real Argo
// Workflows CRDs, which .github/actions/policy-kind applies. No Argo
// controller runs: the spec writes the status fields itself.
var _ = Describe("Argo CronWorkflow collection", Ordered, Label("policy", "cron-workflow"), func() {
	const (
		namespace = "default"
		cronName  = "e2e-nightly-etl"
		runName   = "e2e-nightly-etl-1766000000"
	)
	var client dynamic.Interface
	resource := func(name string) dynamic.ResourceInterface {
		return client.Resource(schema.GroupVersionResource{
			Group: "argoproj.io", Version: "v1alpha1", Resource: name,
		}).Namespace(namespace)
	}

	BeforeAll(func() {
		var err error
		client, err = dynamic.NewForConfig(ctrl.GetConfigOrDie())
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_ = resource("workflows").Delete(context.Background(), runName, metav1.DeleteOptions{})
		_ = resource("cronworkflows").Delete(context.Background(), cronName, metav1.DeleteOptions{})
	})

	It("collects a CronWorkflow whole and its run with only its owner and phase", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		start := func(c collector.ResourceCollector) *collectedSink {
			Expect(c.IsAvailable(ctx)).To(BeTrue(),
				"the Argo Workflows CRDs must be applied by the CI action before this suite runs")
			Expect(c.Start(ctx)).To(Succeed())
			DeferCleanup(func() { _ = c.Stop() })
			return newCollectedSink(c.GetResourceChannel())
		}
		crons := start(collector.NewCronWorkflowCollector(
			client, nil, nil, policyBatchSize, policyBatchTime, logr.Discard(), nil))
		runs := start(collector.NewArgoWorkflowCollector(
			client, nil, nil, policyBatchSize, policyBatchTime, logr.Discard(), nil))

		workflowSpec := map[string]interface{}{
			"entrypoint": "load",
			"templates": []interface{}{map[string]interface{}{
				"name":      "load",
				"container": map[string]interface{}{"image": "busybox", "command": []interface{}{"true"}},
			}},
		}

		By("creating a CronWorkflow and a run it owns")
		cron, err := resource("cronworkflows").Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "CronWorkflow",
			"metadata": map[string]interface{}{"name": cronName},
			"spec": map[string]interface{}{
				"schedules": []interface{}{"0 2 * * *"}, "suspend": false, "workflowSpec": workflowSpec,
			},
		}}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		run := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow",
			"metadata": map[string]interface{}{"name": runName},
			"spec":     workflowSpec,
			"status":   map[string]interface{}{"phase": "Running"},
		}}
		controller := true
		run.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "argoproj.io/v1alpha1", Kind: "CronWorkflow", Name: cronName,
			UID: cron.GetUID(), Controller: &controller,
		}})
		_, err = resource("workflows").Create(ctx, run, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		object := func(sink *collectedSink, event collector.EventType, name string) *unstructured.Unstructured {
			r, found := sink.find(func(r collector.CollectedResource) bool {
				return r.EventType == event && r.Key == namespace+"/"+name
			})
			if !found {
				return nil
			}
			return &unstructured.Unstructured{Object: payloadOf(r)}
		}
		Eventually(func(g gomegatypes.Gomega) {
			got := object(crons, collector.EventTypeAdd, cronName)
			g.Expect(got).NotTo(BeNil())
			templates, _, _ := unstructured.NestedSlice(got.Object, "spec", "workflowSpec", "templates")
			g.Expect(templates).To(HaveLen(1))

			got = object(runs, collector.EventTypeAdd, runName)
			g.Expect(got).NotTo(BeNil())
			g.Expect(metav1.GetControllerOf(got).UID).To(Equal(cron.GetUID()))
			g.Expect(got.Object["spec"]).To(Equal(map[string]interface{}{"entrypoint": "load"}))
		}, 30*time.Second, time.Second).Should(Succeed())

		By("suspending the CronWorkflow and finishing the run")
		_, err = resource("cronworkflows").Patch(ctx, cronName, types.MergePatchType,
			[]byte(`{"spec":{"suspend":true}}`), metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = resource("workflows").Patch(ctx, runName, types.MergePatchType,
			[]byte(`{"status":{"phase":"Succeeded"}}`), metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g gomegatypes.Gomega) {
			got := object(crons, collector.EventTypeUpdate, cronName)
			g.Expect(got).NotTo(BeNil())
			suspended, _, _ := unstructured.NestedBool(got.Object, "spec", "suspend")
			g.Expect(suspended).To(BeTrue())
			got = object(runs, collector.EventTypeUpdate, runName)
			g.Expect(got).NotTo(BeNil())
			phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
			g.Expect(phase).To(Equal("Succeeded"))
		}, 30*time.Second, time.Second).Should(Succeed())

		By("deleting the CronWorkflow")
		Expect(resource("cronworkflows").Delete(ctx, cronName, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() *unstructured.Unstructured {
			return object(crons, collector.EventTypeDelete, cronName)
		}, 30*time.Second, time.Second).ShouldNot(BeNil())
	})
})

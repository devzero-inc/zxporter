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

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/devzero-inc/zxporter/internal/collector"
)

// The Kyverno CEL policy spec drives the real KyvernoPolicyCollector against
// the policies.kyverno.io CRDs (ValidatingPolicy, NamespacedValidatingPolicy,
// ...), which .github/actions/policy-kind applies at a pinned Kyverno release
// next to the kyverno.io install. The collector resolves the served version
// through discovery, so the spec asserts the payload's apiVersion against what
// the API server reports as the group's preferred version rather than a
// literal.

const kyvernoCELE2ENamespace = "kyverno-cel-e2e"

var _ = Describe("Kyverno CEL policy collection", Ordered, Label("policy", "kyverno-cel"), func() {
	var (
		clientset        kubernetes.Interface
		dynamicClient    dynamic.Interface
		discoClient      discovery.DiscoveryInterface
		preferredVersion string
	)

	const (
		vpName  = "e2e-cel-require-team-label"
		nvpName = "e2e-cel-namespaced"
	)

	gvr := func(resource string) schema.GroupVersionResource {
		return schema.GroupVersionResource{Group: "policies.kyverno.io", Version: preferredVersion, Resource: resource}
	}

	BeforeAll(func() {
		cfg := ctrl.GetConfigOrDie()
		var err error
		clientset, err = kubernetes.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		dynamicClient, err = dynamic.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		discoClient, err = discovery.NewDiscoveryClientForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())

		groups, err := discoClient.ServerGroups()
		Expect(err).NotTo(HaveOccurred())
		for _, g := range groups.Groups {
			if g.Name == "policies.kyverno.io" {
				preferredVersion = g.PreferredVersion.Version
			}
		}
		Expect(preferredVersion).NotTo(BeEmpty(),
			"the policies.kyverno.io CRDs must be applied by the CI action before this suite runs")

		_, err = clientset.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: kyvernoCELE2ENamespace},
		}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	AfterAll(func() {
		ctx := context.Background()
		_ = dynamicClient.Resource(gvr("validatingpolicies")).Delete(ctx, vpName, metav1.DeleteOptions{})
		_ = clientset.CoreV1().Namespaces().Delete(ctx, kyvernoCELE2ENamespace, metav1.DeleteOptions{})
	})

	It("collects add, update and delete of cluster-scoped and namespaced CEL policies", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		c := collector.NewKyvernoPolicyCollector(
			dynamicClient, discoClient, nil, policyBatchSize, policyBatchTime, logr.Discard(), nil)
		Expect(c.IsAvailable(ctx)).To(BeTrue())
		Expect(c.Start(ctx)).To(Succeed())
		defer func() { _ = c.Stop() }()
		sink := newCollectedSink(c.GetResourceChannel())

		validatingPolicy := func(name, namespace, kind string, actions ...interface{}) *unstructured.Unstructured {
			meta := map[string]interface{}{"name": name}
			if namespace != "" {
				meta["namespace"] = namespace
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "policies.kyverno.io/" + preferredVersion,
				"kind":       kind,
				"metadata":   meta,
				"spec": map[string]interface{}{
					"validationActions": actions,
					"matchConstraints": map[string]interface{}{
						"resourceRules": []interface{}{map[string]interface{}{
							"apiGroups":   []interface{}{""},
							"apiVersions": []interface{}{"v1"},
							"operations":  []interface{}{"CREATE"},
							"resources":   []interface{}{"pods"},
						}},
					},
					"validations": []interface{}{map[string]interface{}{
						"expression": "has(object.metadata.labels) && 'team' in object.metadata.labels",
						"message":    "the team label is required",
					}},
				},
			}}
		}

		By("creating a ValidatingPolicy and a NamespacedValidatingPolicy")
		_, err := dynamicClient.Resource(gvr("validatingpolicies")).Create(ctx,
			validatingPolicy(vpName, "", "ValidatingPolicy", "Audit"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = dynamicClient.Resource(gvr("namespacedvalidatingpolicies")).Namespace(kyvernoCELE2ENamespace).Create(ctx,
			validatingPolicy(nvpName, kyvernoCELE2ENamespace, "NamespacedValidatingPolicy", "Deny"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		expect := func(key string, eventType collector.EventType, check func(map[string]interface{}) bool) {
			Eventually(func() bool {
				res, found := sink.find(func(r collector.CollectedResource) bool {
					return r.ResourceType == collector.KyvernoPolicy && r.Key == key && r.EventType == eventType
				})
				return found && check(payloadOf(res))
			}, time.Minute, time.Second).Should(BeTrue(), "expected %v event for %s", eventType, key)
		}

		expect(vpName, collector.EventTypeAdd, func(p map[string]interface{}) bool {
			return p["kind"] == "ValidatingPolicy" &&
				p["apiVersion"] == "policies.kyverno.io/"+preferredVersion &&
				p["validationFailureAction"] == "Audit" &&
				p["ruleCount"] == 1
		})
		expect(kyvernoCELE2ENamespace+"/"+nvpName, collector.EventTypeAdd, func(p map[string]interface{}) bool {
			return p["kind"] == "NamespacedValidatingPolicy" &&
				p["namespace"] == kyvernoCELE2ENamespace &&
				p["validationFailureAction"] == "Deny"
		})

		By("switching the ValidatingPolicy to Deny")
		Eventually(func() error {
			current, err := dynamicClient.Resource(gvr("validatingpolicies")).Get(ctx, vpName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			actions := []interface{}{"Deny", "Warn"}
			if err := unstructured.SetNestedSlice(current.Object, actions, "spec", "validationActions"); err != nil {
				return err
			}
			_, err = dynamicClient.Resource(gvr("validatingpolicies")).Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, 30*time.Second, time.Second).Should(Succeed())
		expect(vpName, collector.EventTypeUpdate, func(p map[string]interface{}) bool {
			return p["validationFailureAction"] == "Deny, Warn"
		})

		By("deleting the ValidatingPolicy")
		Expect(dynamicClient.Resource(gvr("validatingpolicies")).Delete(ctx, vpName, metav1.DeleteOptions{})).To(Succeed())
		expect(vpName, collector.EventTypeDelete, func(p map[string]interface{}) bool {
			return p["kind"] == "ValidatingPolicy"
		})
	})
})

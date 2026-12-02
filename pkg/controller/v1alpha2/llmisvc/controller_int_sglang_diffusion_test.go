/*
Copyright 2026 The KServe Authors.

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

package llmisvc_test

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"knative.dev/pkg/kmeta"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc"
	. "github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc/fixture"
)

// sglangDiffusionSentinelImage stands in for the image of the
// kserve-llm-sglang-diffusion runtime. Neither the SGLang template nor the
// diffusion overlay pins an image, so the runtime's must reach the workload.
const sglangDiffusionSentinelImage = "example.com/sentinel-sglang-diffusion-runtime-image:v0"

func createSGLangDiffusionTestService(ctx SpecContext, svcName string, testNs *TestNamespace) *v1alpha2.LLMInferenceService {
	return createModalityTestService(ctx, svcName, testNs,
		llmisvc.SGLangDiffusionServingRuntimeName, "sglang-diffusion", sglangDiffusionSentinelImage)
}

// Reconciler-level coverage for the SGLang Diffusion path: an
// LLMInferenceService with spec.runtime kserve-llm-sglang-diffusion must render
// the SGLang workload template with the diffusion overlay layered on top
// (`sglang serve --model-type diffusion`, long startup probe, writable working
// directory), the load-only EPP profile, and HTTPRoute rules carrying the
// image endpoints to the InferencePool.
var _ = Describe("SGLang Diffusion", func() {
	Context("diffusion runtime scheduler", func() {
		It("should use the load-only modality EPP profile, not the text prefix chain", func(ctx SpecContext) {
			// given
			svcName := "test-llm-sgl-diff-scheduler"
			testNs := NewTestNamespace(ctx, envTest)
			llmSvc := createSGLangDiffusionTestService(ctx, svcName, testNs)
			defer func() {
				testNs.DeleteAndWait(ctx, llmSvc)
			}()

			// then - scheduler deployment carries the modality preset
			expectedDeployment := &appsv1.Deployment{}
			Eventually(func(g Gomega, ctx context.Context) {
				g.Expect(envTest.Get(ctx, types.NamespacedName{
					Name:      kmeta.ChildName(svcName, "-kserve-router-scheduler"),
					Namespace: testNs.Name,
				}, expectedDeployment)).To(Succeed())

				configText, found := getSchedulerConfigText(expectedDeployment)
				g.Expect(found).To(BeTrue(), "Expected preset config in scheduler deployment")

				pluginTypes, err := pluginTypesFromConfig(configText)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pluginTypes).To(ContainElements(
					"active-request-scorer",
					"max-score-picker",
				))
				g.Expect(pluginTypes).NotTo(ContainElement("prefix-cache-affinity-filter"),
					"text prefix chain has no TokenizedRequest for image/video inputs")
				g.Expect(schedulerProfileNames(configText)).To(ConsistOf("default"))
			}).WithContext(ctx).Should(Succeed())
		})
	})

	Context("diffusion runtime workload", func() {
		It("should layer the diffusion overlay on the SGLang template", func(ctx SpecContext) {
			// given
			svcName := "test-llm-sgl-diff-workload"
			testNs := NewTestNamespace(ctx, envTest)
			llmSvc := createSGLangDiffusionTestService(ctx, svcName, testNs)
			defer func() {
				testNs.DeleteAndWait(ctx, llmSvc)
			}()

			// then - the workload launches the diffusion server from the
			// overlay and keeps the rest of the SGLang template.
			workload := &appsv1.Deployment{}
			Eventually(func(g Gomega, ctx context.Context) {
				g.Expect(envTest.Get(ctx, types.NamespacedName{
					Name:      kmeta.ChildName(svcName, "-kserve"),
					Namespace: testNs.Name,
				}, workload)).To(Succeed())

				g.Expect(workload.Spec.Template.Spec.Containers).NotTo(BeEmpty())
				main := workload.Spec.Template.Spec.Containers[0]

				command := strings.Join(main.Command, "\n")
				g.Expect(command).To(ContainSubstring("sglang serve"),
					"command must come from the diffusion overlay")
				g.Expect(command).To(ContainSubstring("--model-type diffusion"))
				g.Expect(command).To(ContainSubstring("--served-model-name"))
				g.Expect(command).NotTo(ContainSubstring("sglang.launch_server"),
					"the SGLang LLM launch command must be replaced by the overlay")
				g.Expect(command).NotTo(ContainSubstring("vllm serve"),
					"the vLLM template must not be selected for the diffusion runtime")
				g.Expect(main.Args).NotTo(ContainElement("--omni"),
					"--omni is a vLLM-Omni flag")

				g.Expect(main.Image).To(Equal(sglangDiffusionSentinelImage),
					"engine image must come from the ServingRuntime named by spec.runtime")
				g.Expect(main.WorkingDir).To(Equal("/home"))
				g.Expect(main.StartupProbe).NotTo(BeNil())
				g.Expect(main.StartupProbe.FailureThreshold).To(Equal(int32(120)),
					"startup probe must come from the diffusion overlay")
				g.Expect(main.LivenessProbe).NotTo(BeNil(),
					"liveness probe must be inherited from the SGLang template")
				g.Expect(main.SecurityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()),
					"security context must be inherited from the SGLang template")
			}).WithContext(ctx).Should(Succeed())
		})
	})

	Context("diffusion runtime routes", func() {
		It("should expose the image endpoints to the InferencePool", func(ctx SpecContext) {
			// given
			svcName := "test-llm-sgl-diff-routes"
			testNs := NewTestNamespace(ctx, envTest)
			llmSvc := createSGLangDiffusionTestService(ctx, svcName, testNs)
			defer func() {
				testNs.DeleteAndWait(ctx, llmSvc)
			}()

			// then - path rules rewrite the image prefix to the pool
			Eventually(func(g Gomega, ctx context.Context) {
				routes, err := managedRoutes(ctx, llmSvc)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(routes).ToNot(BeEmpty())

				var got []string
				var sawImagesPrefix, sawImagesPublisher bool
				for _, r := range routes {
					for _, rule := range r.Spec.Rules {
						isPool := false
						for _, b := range rule.BackendRefs {
							if b.Kind != nil && *b.Kind == "InferencePool" {
								isPool = true
							}
						}
						if !isPool {
							continue
						}
						for _, m := range rule.Matches {
							if m.Path == nil || m.Path.Type == nil {
								continue
							}
							typ := *m.Path.Type
							v := ptr.Deref(m.Path.Value, "")
							got = append(got, fmt.Sprintf("%s %s", typ, v))
							if typ != gwapiv1.PathMatchPathPrefix || !strings.HasSuffix(v, "/v1/images") {
								continue
							}
							if strings.HasPrefix(v, "/publishers/") {
								sawImagesPublisher = true
							} else {
								sawImagesPrefix = true
							}
						}
					}
				}
				g.Expect(sawImagesPrefix).To(BeTrue(), "expected PathPrefix images rule to InferencePool, got %v", got)
				g.Expect(sawImagesPublisher).To(BeTrue(), "expected publisher-qualified images rule to InferencePool, got %v", got)
			}).WithContext(ctx).Should(Succeed())
		})
	})
})

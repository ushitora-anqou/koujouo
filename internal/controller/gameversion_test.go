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

package controller_test

import (
	"context"
	"errors"
	"sync"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo DSL imports are the framework convention.
	. "github.com/onsi/gomega"    //nolint:revive // Gomega DSL imports are the framework convention.

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
	"github.com/ushitora-anqou/koujouo/internal/controller"
)

const (
	// testLatestGameVersion and testNextLatestGameVersion are the stable
	// releases the stub resolver reports.
	testLatestGameVersion     = "2.1.25"
	testNextLatestGameVersion = "2.1.28"
)

// errTestFactorioUnreachable is the lookup error the stub resolver returns
// while a test simulates an unreachable factorio.com.
var errTestFactorioUnreachable = errors.New("factorio.com is unreachable")

// stubGameVersionResolver is a GameVersionResolver the tests control.
type stubGameVersionResolver struct {
	mutex   sync.Mutex
	version string
	err     error
	calls   int
}

// LatestStableGameVersion returns the configured version or error.
func (s *stubGameVersionResolver) LatestStableGameVersion(context.Context) (string, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.calls++

	if s.err != nil {
		return "", s.err
	}

	return s.version, nil
}

// setVersion changes the latest stable version the stub reports.
func (s *stubGameVersionResolver) setVersion(version string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.version = version
}

// setError makes the stub fail its next lookups with err.
func (s *stubGameVersionResolver) setError(err error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.err = err
}

// callCount returns how many times the resolver was called.
func (s *stubGameVersionResolver) callCount() int {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return s.calls
}

// createServerWithoutGameVersion creates a FactorioServer whose
// spec.gameVersion is unset.
func createServerWithoutGameVersion(ctx context.Context, name, pvcName string) {
	server := &koujouoanqounetv1.FactorioServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		Spec:       minimalServerSpec("", pvcName),
	}

	Expect(k8sClient.Create(ctx, server)).To(Succeed())
}

var _ = Describe("FactorioServer without spec.gameVersion", func() {
	var (
		fakeAgent  *fakeAgentServer
		resolver   *stubGameVersionResolver
		reconciler *controller.FactorioServerReconciler
	)

	BeforeEach(func() {
		fakeAgent = newFakeAgentServer()
		resolver = &stubGameVersionResolver{version: testLatestGameVersion}
		reconciler = newTestReconciler(fakeAgent)
		reconciler.GameVersionResolver = resolver
	})

	Context("When the agent is reachable", func() {
		const serverName = "fsrv-latest"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createServerWithoutGameVersion(ctx, serverName, serverName+"-saves")
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should configure the latest stable version when gameVersion is unset", func() {
			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(1))
			Expect(configurations[0].gameVersion).To(Equal(testLatestGameVersion))
			Expect(resolver.callCount()).To(Equal(1))
			Expect(eventReasons(reconciler)).To(ContainElement("AgentConfigured"))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.CurrentGameVersion).To(Equal(testLatestGameVersion))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")
		})

		It("should not reconfigure while the latest stable version stays the same", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))
			Expect(fakeAgent.configurations()).To(HaveLen(1))
			Expect(resolver.callCount()).To(Equal(2))
		})

		It("should follow a newly published stable version", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			resolver.setVersion(testNextLatestGameVersion)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].gameVersion).To(Equal(testNextLatestGameVersion))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.CurrentGameVersion).To(Equal(testNextLatestGameVersion))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")
		})

		It("should report a failed lookup and keep the running version", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			resolver.setError(errTestFactorioUnreachable)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseFailed))
			Expect(server.Status.CurrentGameVersion).To(Equal(testLatestGameVersion))
			expectCondition(server, "Ready", metav1.ConditionFalse, "GameVersionUnavailable")
			expectCondition(server, "Progressing", metav1.ConditionFalse, "GameVersionUnavailable")
			expectCondition(server, "Suspended", metav1.ConditionFalse, "GameVersionUnavailable")

			By("configuring the agent once the lookup recovers")

			resolver.setError(nil)
			resolver.setVersion(testNextLatestGameVersion)

			result, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].gameVersion).To(Equal(testNextLatestGameVersion))

			server = fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.CurrentGameVersion).To(Equal(testNextLatestGameVersion))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")
		})

		It("should wait for the latest version before the first configure", func() {
			resolver.setError(errTestFactorioUnreachable)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))
			Expect(fakeAgent.configurations()).To(BeEmpty())

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseFailed))
			expectCondition(server, "Ready", metav1.ConditionFalse, "GameVersionUnavailable")

			resolver.setError(nil)

			result, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(1))
			Expect(configurations[0].gameVersion).To(Equal(testLatestGameVersion))
		})
	})

	Context("When gameVersion is set explicitly", func() {
		const serverName = "fsrv-pinned"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should use the explicit version without resolving the latest one", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolver.callCount()).To(Equal(0))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(1))
			Expect(configurations[0].gameVersion).To(Equal(testGameVersion))

			By("switching to the latest stable version when gameVersion is cleared")

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.GameVersion = ""
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))
			Expect(resolver.callCount()).To(Equal(1))

			configurations = fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].gameVersion).To(Equal(testLatestGameVersion))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.CurrentGameVersion).To(Equal(testLatestGameVersion))
		})

		It("should still reject an invalid explicit gameVersion", func() {
			server := &koujouoanqounetv1.FactorioServer{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-invalid"},
				Spec:       minimalServerSpec("not-a-version", serverName+"-saves"),
			}

			err := k8sClient.Create(ctx, server)
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})
	})
})

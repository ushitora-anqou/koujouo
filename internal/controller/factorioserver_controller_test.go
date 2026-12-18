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
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo DSL imports are the framework convention.
	. "github.com/onsi/gomega"    //nolint:revive // Gomega DSL imports are the framework convention.

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
	"github.com/ushitora-anqou/koujouo/internal/controller"
	"github.com/ushitora-anqou/koujouo/internal/controller/resources"
	"github.com/ushitora-anqou/koujouo/internal/version"
	rpcapi "github.com/ushitora-anqou/koujouo/rpc"
)

const (
	testNamespace       = "default"
	testControllerImage = "koujouo-test/controller:v0.0.1"

	// testNextControllerImage is a controller image of another build; only
	// the agent container image of the pod template changes with it.
	testNextControllerImage = "koujouo-test/controller:v0.0.2"

	testPollInterval  = 30 * time.Second
	testRetryInterval = 5 * time.Second

	// testManagerNamespace is the namespace the test reconciler runs in, as
	// POD_NAMESPACE of the manager Deployment names it in a cluster.
	testManagerNamespace = "koujouo-system"

	// testProgressInterval is short so a test observes a configure in
	// flight without waiting for the production poll interval.
	testProgressInterval = 10 * time.Millisecond

	// testStopHoldWindow is how long the stop test keeps the agent silent
	// and asserts that the reconcile waits, and testStopDeadline bounds
	// the waits around it. Both stay far below the leave timeout of the
	// spec, so the test finishes in seconds.
	testStopHoldWindow = 100 * time.Millisecond
	testStopDeadline   = 5 * time.Second

	expectedGracePeriodSeconds = 900
	expectedGameUDPPort        = 34197
	expectedAgentRPCPort       = 9550

	expectedAgentLivenessDelay    = 10
	expectedAgentLivenessPeriod   = 20
	expectedAgentLivenessTimeout  = 5
	expectedAgentLivenessFailures = 3

	testGameVersion     = "2.0.0"
	testNextGameVersion = "2.1.0"
	configINIKey        = "config.ini"

	testDiscordWebhookURL    = "https://discord.example.com/webhook/test"
	testDiscordWebhookURLTwo = "https://discord.example.com/webhook/second"
	testDiscordWebhookKey    = "discordWebhookURL"
	testDiscordWebhookKeyTwo = "discordWebhookURL2"
	testDiscordSuspendedBody = `{"content":"Server suspended","username":"Factorio"}`
	testDiscordContentType   = "application/json"
)

var _ = Describe("FactorioServer Controller", func() {
	var (
		fakeAgent  *fakeAgentServer
		reconciler *controller.FactorioServerReconciler
	)

	BeforeEach(func() {
		fakeAgent = newFakeAgentServer()
		reconciler = newTestReconciler(fakeAgent)
	})

	Context("When the agent Pod is not reachable yet", func() {
		const serverName = "fsrv-wait"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should create the StatefulSet and requeue while the Pod is missing", func() {
			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			expectAgentStatefulSet(ctx, serverName, serverName+"-saves")

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhasePending))
			expectCondition(server, "Ready", metav1.ConditionFalse, "AgentUnavailable")
			expectCondition(server, "Progressing", metav1.ConditionTrue, "AgentUnavailable")
		})

		It("should requeue when dialing the agent fails", func() {
			createReadyAgentPod(ctx, serverName)

			reconciler = newTestReconciler(nil)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhasePending))
			expectCondition(server, "Progressing", metav1.ConditionTrue, "AgentUnavailable")
		})

		It("should not write the StatefulSet again while nothing drifts", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			created := expectAgentStatefulSet(ctx, serverName, serverName+"-saves")

			// The second reconcile finds the StatefulSet as desired, so
			// CreateOrUpdate must leave it untouched: a write would bump the
			// resource version, which is set to a new value on every update.
			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			Expect(
				expectAgentStatefulSet(ctx, serverName, serverName+"-saves").ResourceVersion,
			).To(Equal(created.ResourceVersion))
		})
	})

	Context("When reconciling the agent token Secret", func() {
		const serverName = "fsrv-token"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should create the token Secret with an owner reference", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			secret := fetchAgentTokenSecret(ctx, serverName)

			Expect(secret.Data).To(HaveKey(resources.AgentTokenKey))
			// 32 random bytes, hex encoded.
			Expect(string(secret.Data[resources.AgentTokenKey])).To(MatchRegexp("^[0-9a-f]{64}$"))

			owner := metav1.GetControllerOf(secret)
			Expect(owner).NotTo(BeNil())
			Expect(owner.Kind).To(Equal("FactorioServer"))
			Expect(owner.Name).To(Equal(serverName))
		})

		It("should keep the token of an existing Secret", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			created := fetchAgentTokenSecret(ctx, serverName)

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			kept := fetchAgentTokenSecret(ctx, serverName)

			// The token is not rotated: the agent of the running Pod keeps
			// the file it mounted.
			Expect(kept.Data[resources.AgentTokenKey]).To(Equal(created.Data[resources.AgentTokenKey]))
			Expect(kept.ResourceVersion).To(Equal(created.ResourceVersion))
		})

		It("should create a new token when the Secret is deleted", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			removed := fetchAgentTokenSecret(ctx, serverName)
			Expect(k8sClient.Delete(ctx, removed)).To(Succeed())

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			recreated := fetchAgentTokenSecret(ctx, serverName)
			Expect(recreated.Data[resources.AgentTokenKey]).NotTo(BeEmpty())
			Expect(recreated.Data[resources.AgentTokenKey]).NotTo(Equal(removed.Data[resources.AgentTokenKey]))
		})

		It("should mount the token Secret on a StatefulSet written before it", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			// Simulate a StatefulSet created by a controller that did not
			// mount the token Secret yet: the volume and the mount of an
			// owned field have to come back, or the Pod of the new template
			// would start without the token.
			existing := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testNamespace, Name: serverName,
			}, existing)).To(Succeed())

			existing.Spec.Template.Spec.Volumes = slices.DeleteFunc(existing.Spec.Template.Spec.Volumes,
				func(volume corev1.Volume) bool { return volume.Name == resources.AgentTokenVolumeName })
			existing.Spec.Template.Spec.Containers[0].VolumeMounts = slices.DeleteFunc(
				existing.Spec.Template.Spec.Containers[0].VolumeMounts,
				func(mount corev1.VolumeMount) bool { return mount.Name == resources.AgentTokenVolumeName })

			Expect(k8sClient.Update(ctx, existing)).To(Succeed())

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			repaired := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testNamespace, Name: serverName,
			}, repaired)).To(Succeed())

			Expect(volumeByName(repaired.Spec.Template.Spec.Volumes, resources.AgentTokenVolumeName).
				Secret.SecretName).To(Equal(resources.AgentTokenSecretName(fetchServer(ctx, serverName))))

			mounts := repaired.Spec.Template.Spec.Containers[0].VolumeMounts
			Expect(volumeMountByName(mounts, resources.AgentTokenVolumeName).MountPath).
				To(Equal(resources.AgentTokenMountPath))
		})
	})

	Context("When the agent is reachable", func() {
		const serverName = "fsrv-run"

		BeforeEach(func() {
			fakeAgent.setPlayers(2)

			createTestPVC(ctx, serverName+"-saves")
			createTestConfigMap(ctx, serverName+"-config")
			createTestSecret(ctx, serverName+"-secrets")
			createFullServer(ctx, serverName)
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should create a StatefulSet reflecting the spec", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			statefulSet := expectAgentStatefulSet(ctx, serverName, serverName+"-saves")

			container := statefulSet.Spec.Template.Spec.Containers[0]
			Expect(container.Resources.Requests.Cpu().String()).To(Equal("100m"))
			Expect(container.Resources.Requests.Memory().String()).To(Equal("256Mi"))

			// A private registry needs the Secret on the agent Pod.
			Expect(statefulSet.Spec.Template.Spec.ImagePullSecrets).To(ConsistOf(
				corev1.LocalObjectReference{Name: serverName + "-registry"}))
		})

		It("should mount the agent token Secret read-only", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			statefulSet := expectAgentStatefulSet(ctx, serverName, serverName+"-saves")
			podSpec := statefulSet.Spec.Template.Spec

			// The volume mounts the Secret the controller created.
			Expect(fetchAgentTokenSecret(ctx, serverName).Data).To(HaveKey(resources.AgentTokenKey))

			tokenVolume := volumeByName(podSpec.Volumes, resources.AgentTokenVolumeName)
			Expect(tokenVolume.Secret).NotTo(BeNil())
			Expect(tokenVolume.Secret.SecretName).To(Equal(resources.AgentTokenSecretName(fetchServer(ctx, serverName))))
			// fsGroup 65532 reads the file as its group, so 0440 is enough
			// and the agent needs no ownership of the Secret.
			Expect(tokenVolume.Secret.DefaultMode).NotTo(BeNil())
			Expect(*tokenVolume.Secret.DefaultMode).To(Equal(int32(0o440)))

			mount := volumeMountByName(podSpec.Containers[0].VolumeMounts, resources.AgentTokenVolumeName)
			Expect(mount.MountPath).To(Equal(resources.AgentTokenMountPath))
			Expect(mount.ReadOnly).To(BeTrue())
		})

		It("should keep the game running across controller image upgrades", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			statefulSet := expectAgentStatefulSet(ctx, serverName, serverName+"-saves")

			// The agent binary is replaced in place with execve(2), so the
			// pod must not be rolled when the controller image changes.
			Expect(statefulSet.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))

			// A storage class that hands out root-owned volumes must stay
			// writable by the nonroot agent.
			podSecurityContext := statefulSet.Spec.Template.Spec.SecurityContext
			Expect(podSecurityContext).NotTo(BeNil())
			Expect(podSecurityContext.FSGroup).NotTo(BeNil())
			Expect(*podSecurityContext.FSGroup).To(Equal(int64(65532)))
			Expect(podSecurityContext.RunAsNonRoot).NotTo(BeNil())
			Expect(*podSecurityContext.RunAsNonRoot).To(BeTrue())
		})

		It("should repair the update strategy and the pod security context on an existing StatefulSet", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			// Simulate a StatefulSet written before these fields were owned.
			existing := &appsv1.StatefulSet{}
			err = k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: serverName}, existing)
			Expect(err).NotTo(HaveOccurred())

			existing.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.RollingUpdateStatefulSetStrategyType,
			}
			existing.Spec.Template.Spec.SecurityContext = nil
			existing.Spec.Template.Spec.AutomountServiceAccountToken = nil
			existing.Spec.Template.Spec.ImagePullSecrets = nil
			existing.Spec.Template.Spec.Containers[0].SecurityContext = nil
			existing.Spec.Template.Spec.Containers[0].LivenessProbe = nil

			err = k8sClient.Update(ctx, existing)
			Expect(err).NotTo(HaveOccurred())

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			statefulSet := expectAgentStatefulSet(ctx, serverName, serverName+"-saves")
			Expect(statefulSet.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))

			podSecurityContext := statefulSet.Spec.Template.Spec.SecurityContext
			Expect(podSecurityContext).NotTo(BeNil())
			Expect(podSecurityContext.FSGroup).NotTo(BeNil())
			Expect(*podSecurityContext.FSGroup).To(Equal(int64(65532)))

			containerSecurityContext := statefulSet.Spec.Template.Spec.Containers[0].SecurityContext
			Expect(containerSecurityContext).NotTo(BeNil())
			Expect(containerSecurityContext.ReadOnlyRootFilesystem).NotTo(BeNil())
			Expect(*containerSecurityContext.ReadOnlyRootFilesystem).To(BeTrue())

			// The liveness probe of a StatefulSet written before it was
			// owned comes back as well.
			Expect(statefulSet.Spec.Template.Spec.Containers[0].LivenessProbe).NotTo(BeNil())

			// The agent never talks to the API server, so the ServiceAccount
			// token must not come back either.
			Expect(*statefulSet.Spec.Template.Spec.AutomountServiceAccountToken).To(BeFalse())

			// The image pull Secrets the spec names come back as well.
			Expect(statefulSet.Spec.Template.Spec.ImagePullSecrets).To(ConsistOf(
				corev1.LocalObjectReference{Name: serverName + "-registry"}))
		})

		It("should remove the legacy ephemeral game volume", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			existing := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testNamespace, Name: serverName,
			}, existing)).To(Succeed())

			existing.Spec.Template.Spec.Volumes = append(existing.Spec.Template.Spec.Volumes, corev1.Volume{
				Name:         "game",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			})
			Expect(k8sClient.Update(ctx, existing)).To(Succeed())

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			repaired := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testNamespace, Name: serverName,
			}, repaired)).To(Succeed())
			Expect(repaired.Spec.Template.Spec.Volumes).To(HaveLen(2))
			Expect(repaired.Spec.Template.Spec.Volumes).NotTo(ContainElement(
				HaveField("Name", "game")))
		})

		It("should configure the agent and report its status", func() {
			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(1))

			sent := configurations[0]
			Expect(sent.gameVersion).To(Equal(testGameVersion))
			Expect(sent.fileNames).To(ConsistOf("config.ini", "server-whitelist.json"))
			Expect(sent.leaveTimeoutSeconds).To(Equal(int32(90)))
			Expect(sent.discordWebhookURL).To(Equal(testDiscordWebhookURL))
			Expect(sent.discordWebhookURLs).To(Equal([]string{testDiscordWebhookURL}))
			Expect(sent.backupEndpointURL).To(Equal("https://s3.us-west-00.backblazeb2.com"))
			Expect(sent.backupBucket).To(Equal("test-bucket"))
			Expect(sent.backupAccessKeyID).To(Equal("test-access-key-id"))
			Expect(sent.backupSecretAccessKey).To(Equal("test-secret-access-key"))
			Expect(sent.backupRetentionCount).To(Equal(int32(7)))
			Expect(sent.backupIntervalSeconds).To(Equal(int32(120)))
			Expect(sent.downloadUsername).To(Equal("test-username"))
			Expect(sent.downloadToken).To(Equal("test-token"))

			// The call carries the token of the Secret the controller
			// created, which the agent compares with its mounted file.
			Expect(sent.token).To(Equal(
				string(fetchAgentTokenSecret(ctx, serverName).Data[resources.AgentTokenKey])))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.CurrentGameVersion).To(Equal(testGameVersion))
			Expect(server.Status.OnlinePlayers).To(Equal(int32(2)))
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")
			expectCondition(server, "Progressing", metav1.ConditionFalse, "Running")
			expectCondition(server, "Suspended", metav1.ConditionFalse, "Running")
		})

		It("should not reconfigure an unchanged server", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))
			Expect(fakeAgent.configurations()).To(HaveLen(1))
		})

		It("should reconfigure on a game version change", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.GameVersion = testNextGameVersion
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].gameVersion).To(Equal(testNextGameVersion))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.CurrentGameVersion).To(Equal(testNextGameVersion))
		})

		It("should reconfigure on a reported version drift", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			fakeAgent.setGameVersion("1.0.0")

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].gameVersion).To(Equal(testGameVersion))
		})

		It("should retry a configure after the agent reported a failure", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))

			// The agent applies the configuration before it downloads and
			// starts the game, so a failed configure still reports the game
			// version of the spec: only the phase tells the failure apart.
			fakeAgent.setPhase(rpcapi.Phase_failed)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].gameVersion).To(Equal(testGameVersion))

			server = fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))

			By("not configuring again once the agent runs")

			fakeAgent.setPhase(rpcapi.Phase_running)

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(2))
		})

		It("should report draining and saving while the agent applies a version change", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			// The fake agent walks through the phases of a real version
			// change. It holds each one until the test has seen it on the
			// FactorioServer status, which proves the controller keeps
			// reporting while its configure call is still in flight.
			proceed := make(chan struct{})

			fakeAgent.setOnConfigure(func(f *fakeAgentServer, _ *recordedConfig) {
				for _, phase := range []rpcapi.Phase{rpcapi.Phase_draining, rpcapi.Phase_saving} {
					f.setPhase(phase)
					<-proceed
				}
			})

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.GameVersion = testNextGameVersion
			})

			// The reconcile runs until the walk is over; its result is read
			// once at the end, so the poller must not consume it.
			done := make(chan error, 1)
			reconcileFinished := make(chan struct{})

			go func() {
				defer GinkgoRecover()
				defer close(reconcileFinished)

				_, err := reconcileOnce(ctx, reconciler, serverName)
				done <- err
			}()

			// Poll the status like a kubectl user would and record every
			// phase change in order. A phase that lasts a few polls is
			// reported once; no phase can be skipped over.
			seen := make(chan koujouoanqounetv1.FactorioServerPhase, 16)

			go func() {
				defer GinkgoRecover()
				defer close(seen)

				last := koujouoanqounetv1.FactorioServerPhase("")

				for {
					select {
					case <-reconcileFinished:
						return
					default:
					}

					phase := fetchServerQuietly(ctx, serverName).Status.Phase
					if phase != last {
						last = phase
						seen <- phase
					}

					time.Sleep(testProgressInterval / 2)
				}
			}()

			Eventually(seen).Should(Receive(Equal(koujouoanqounetv1.PhaseDraining)))

			// The configure call is still in flight: the agent holds the
			// draining phase until released below.
			Consistently(reconcileFinished, testProgressInterval*20).ShouldNot(BeClosed())

			proceed <- struct{}{}

			// Draining is reported first; Saving follows it.
			Eventually(seen).Should(Receive(Equal(koujouoanqounetv1.PhaseSaving)))

			proceed <- struct{}{}

			Eventually(done).Should(Receive(BeNil()))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.CurrentGameVersion).To(Equal(testNextGameVersion))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")
		})
	})

	Context("When the agent crashed and the Pod restarted", func() {
		const serverName = "fsrv-restart"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createTestConfigMap(ctx, serverName+"-config")
			createTestSecret(ctx, serverName+"-secrets")
			createFullServer(ctx, serverName)
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should continue with the agent that resumed the cached configuration", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))

			By("seeing no agent while the crashed Pod restarts")

			// The agent exits on a game crash, so nothing answers on the
			// Pod address until the kubelet started the container again.
			// The container keeps its restart count and its state volume.
			reconciler.Dialer = &failingDialer{}

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			server = fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhasePending))
			expectCondition(server, "Ready", metav1.ConditionFalse, "AgentUnavailable")
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))

			By("continuing with the restarted agent that resumed the game")

			// The restarted agent starts the game from the cached
			// configuration without a configure call, so it reports the
			// running game of the same version. The status generation and
			// the game version still match the spec, so the controller
			// sends no configuration again.
			resumed := newFakeAgentServer()
			resumed.setGameVersion(testGameVersion)
			resumed.setPhase(rpcapi.Phase_running)

			reconciler.Dialer = &fakeAgentDialer{agent: resumed}

			result, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			Expect(resumed.configurations()).To(BeEmpty())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			server = fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.CurrentGameVersion).To(Equal(testGameVersion))
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")
		})
	})

	Context("When a referenced ConfigMap or Secret changes", func() {
		const serverName = "fsrv-refchange"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createTestConfigMap(ctx, serverName+"-config")
			createTestSecret(ctx, serverName+"-secrets")
			createFullServer(ctx, serverName)
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should reconfigure the agent when the referenced ConfigMap changes", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			delivered := fetchServer(ctx, serverName).Status.ObservedConfigHash
			Expect(delivered).NotTo(BeEmpty())

			// Only the content of the ConfigMap changes: the generation of
			// the FactorioServer never sees an edit of a referenced object.
			updateTestConfigMapData(ctx, serverName+"-config", configINIKey,
				"[path]\nwrite-data=/var/lib/koujouo/write-data\n[general]\nauto-save-interval=10\n")

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))
			Expect(fakeAgent.configurations()).To(HaveLen(2))

			Expect(fetchServer(ctx, serverName).Status.ObservedConfigHash).NotTo(Equal(delivered))

			By("not configuring again while the ConfigMap stays as it is")

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(2))
		})

		It("should deliver a changed Secret value on the next configure", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			const rotated = "https://discord.example.com/webhook/rotated"

			updateTestSecretData(ctx, serverName+"-secrets", testDiscordWebhookKey, rotated)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].discordWebhookURL).To(Equal(rotated))
			Expect(configurations[1].discordWebhookURLs).To(Equal([]string{rotated}))
		})

		It("should reconfigure when a listed Discord webhook changes", func() {
			const rotatedURL = "https://discord.example.com/webhook/second-rotated"

			updateTestSecretData(ctx, serverName+"-secrets", testDiscordWebhookKeyTwo, testDiscordWebhookURLTwo)

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Notification = &koujouoanqounetv1.NotificationSpec{
					DiscordWebhookURL: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: serverName + "-secrets"},
						Key:                  testDiscordWebhookKey,
					},
					DiscordWebhookURLs: []corev1.SecretKeySelector{{
						LocalObjectReference: corev1.LocalObjectReference{Name: serverName + "-secrets"},
						Key:                  testDiscordWebhookKeyTwo,
					}},
				}
			})

			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			first := fakeAgent.configurations()[0]
			Expect(first.discordWebhookURL).To(Equal(testDiscordWebhookURL))
			Expect(first.discordWebhookURLs).To(Equal([]string{
				testDiscordWebhookURL,
				testDiscordWebhookURLTwo,
			}))

			delivered := fetchServer(ctx, serverName).Status.ObservedConfigHash
			Expect(delivered).NotTo(BeEmpty())

			updateTestSecretData(ctx, serverName+"-secrets", testDiscordWebhookKeyTwo, rotatedURL)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			configurations := fakeAgent.configurations()
			Expect(configurations).To(HaveLen(2))
			Expect(configurations[1].discordWebhookURL).To(Equal(testDiscordWebhookURL))
			Expect(configurations[1].discordWebhookURLs).To(Equal([]string{
				testDiscordWebhookURL,
				rotatedURL,
			}))
			Expect(fetchServer(ctx, serverName).Status.ObservedConfigHash).NotTo(Equal(delivered))
		})
	})

	Context("When the agent Pod runs an outdated pod template", func() {
		const serverName = "fsrv-template"

		var (
			// agentPod returns the agent Pod of the server, or nil when the
			// StatefulSet has to create it again.
			agentPod func() *corev1.Pod

			// agentStatefulSet returns the agent StatefulSet of the server.
			agentStatefulSet func() *appsv1.StatefulSet
		)

		BeforeEach(func() {
			agentPod = func() *corev1.Pod {
				pod := &corev1.Pod{}

				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testNamespace, Name: serverName + "-0",
				}, pod)
				if errors.IsNotFound(err) {
					return nil
				}

				Expect(err).NotTo(HaveOccurred())

				return pod
			}

			agentStatefulSet = func() *appsv1.StatefulSet {
				statefulSet := &appsv1.StatefulSet{}

				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testNamespace, Name: serverName,
				}, statefulSet)
				Expect(err).NotTo(HaveOccurred())

				return statefulSet
			}

			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should recreate the Pod when the save PersistentVolumeClaim changes", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(agentPod()).NotTo(BeNil())

			// The StatefulSet update strategy is OnDelete, so the template
			// change alone reaches no Pod: the controller has to delete it.
			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.SavePersistentVolumeClaimName = serverName + "-saves-next"
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			Expect(agentPod()).To(BeNil())
			Expect(eventReasons(reconciler)).To(ContainElement("AgentPodRecreated"))

			Expect(volumeByName(agentStatefulSet().Spec.Template.Spec.Volumes, resources.SavesVolumeName).
				PersistentVolumeClaim.ClaimName).To(Equal(serverName + "-saves-next"))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhasePending))
			expectCondition(server, "Progressing", metav1.ConditionTrue, "AgentUnavailable")
		})

		It("should recreate the Pod when the agent resources change", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Agent = &koujouoanqounetv1.AgentSpec{
					Resources: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				}
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			Expect(agentPod()).To(BeNil())
			Expect(eventReasons(reconciler)).To(ContainElement("AgentPodRecreated"))

			Expect(agentStatefulSet().Spec.Template.Spec.Containers[0].Resources.Requests.Memory().String()).
				To(Equal("512Mi"))
		})

		It("should keep the Pod when only the controller image changes", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			hash := agentStatefulSet().Spec.Template.Annotations[resources.TemplateHashAnnotation]
			Expect(hash).NotTo(BeEmpty())

			// The agent replaces its own binary in place, so an image
			// change must not recreate the Pod; the fake agent reports the
			// version of this build, so no upgrade runs either.
			reconciler.ControllerImage = testNextControllerImage

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			pod := agentPod()
			Expect(pod).NotTo(BeNil())
			Expect(pod.DeletionTimestamp).To(BeNil())
			Expect(eventReasons(reconciler)).NotTo(ContainElement("AgentPodRecreated"))
			Expect(fakeAgent.agentUpgrades()).To(BeEmpty())

			statefulSet := agentStatefulSet()
			Expect(statefulSet.Spec.Template.Spec.Containers[0].Image).To(Equal(testNextControllerImage))
			Expect(statefulSet.Spec.Template.Annotations[resources.TemplateHashAnnotation]).To(Equal(hash))
			Expect(hash).To(Equal(podTemplateHashOf(ctx, serverName, testNextControllerImage)))
		})

		It("should not delete the Pod again while it is being deleted", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			markPodTerminating(ctx, serverName)

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.SavePersistentVolumeClaimName = serverName + "-saves-next"
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			pod := agentPod()
			Expect(pod).NotTo(BeNil())
			Expect(pod.DeletionTimestamp).NotTo(BeNil())
			Expect(eventReasons(reconciler)).NotTo(ContainElement("AgentPodRecreated"))
		})

		It("should keep the annotations of the pod template it does not own", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			statefulSet := agentStatefulSet()
			statefulSet.Spec.Template.Annotations["example.com/note"] = "owned by the user"
			Expect(k8sClient.Update(ctx, statefulSet)).To(Succeed())

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			statefulSet = agentStatefulSet()
			Expect(statefulSet.Spec.Template.Annotations).To(HaveKeyWithValue("example.com/note", "owned by the user"))
			Expect(statefulSet.Spec.Template.Annotations).To(
				HaveKeyWithValue(resources.TemplateHashAnnotation, podTemplateHashOf(ctx, serverName, testControllerImage)))

			Expect(agentPod()).NotTo(BeNil())
			Expect(eventReasons(reconciler)).NotTo(ContainElement("AgentPodRecreated"))
		})
	})

	Context("When reconciling the agent NetworkPolicy", func() {
		const serverName = "fsrv-netpol"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should admit the game port from anywhere and the RPC port from the manager only", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			networkPolicy := expectAgentNetworkPolicy(ctx, serverName)

			Expect(networkPolicy.Spec.PodSelector.MatchLabels).To(
				HaveKeyWithValue(resources.FactorioServerLabelKey, serverName))
			// Egress stays open: the agent downloads the game, uploads the
			// saves and posts to Discord.
			Expect(networkPolicy.Spec.PolicyTypes).To(ConsistOf(networkingv1.PolicyTypeIngress))

			ingress := networkPolicy.Spec.Ingress
			Expect(ingress).To(HaveLen(2))

			Expect(ingress[0].From).To(BeEmpty(), "the game port must stay open to every source")
			Expect(ingress[0].Ports).To(HaveLen(1))
			Expect(*ingress[0].Ports[0].Protocol).To(Equal(corev1.ProtocolUDP))
			Expect(ingress[0].Ports[0].Port.IntVal).To(Equal(int32(expectedGameUDPPort)))

			Expect(ingress[1].Ports).To(HaveLen(1))
			Expect(*ingress[1].Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
			Expect(ingress[1].Ports[0].Port.IntVal).To(Equal(int32(expectedAgentRPCPort)))

			Expect(ingress[1].From).To(HaveLen(1))
			namespaceSelector := ingress[1].From[0].NamespaceSelector
			Expect(namespaceSelector).NotTo(BeNil())
			Expect(namespaceSelector.MatchLabels).To(
				HaveKeyWithValue("kubernetes.io/metadata.name", testManagerNamespace))
			Expect(ingress[1].From[0].PodSelector).To(BeNil(), "the RPC port is open to the manager namespace only")

			By("keeping the NetworkPolicy when the server is suspended")

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = true
			})

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			// The owner reference removes the policy together with the
			// FactorioServer, so the suspension leaves it in place.
			expectAgentNetworkPolicy(ctx, serverName)
		})

		It("should not create a NetworkPolicy without the manager namespace", func() {
			reconciler.ManagerNamespace = ""

			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			key := types.NamespacedName{Namespace: testNamespace, Name: serverName + "-agent"}

			lookupErr := k8sClient.Get(ctx, key, &networkingv1.NetworkPolicy{})
			Expect(errors.IsNotFound(lookupErr)).To(BeTrue())
		})
	})

	Context("When suspending the server", func() {
		const serverName = "fsrv-suspend"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createTestConfigMap(ctx, serverName+"-config")
			createTestSecret(ctx, serverName+"-secrets")
			createFullServer(ctx, serverName)
			createReadyAgentPod(ctx, serverName)
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should stop the agent, delete the StatefulSet and keep the PVC", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = true
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			Expect(fakeAgent.stopCount()).To(Equal(1))

			// The stop call carries the token of the Secret, or the agent
			// refuses to stop the game.
			Expect(fakeAgent.stopTokensOf()).To(ConsistOf(
				string(fetchAgentTokenSecret(ctx, serverName).Data[resources.AgentTokenKey])))

			stsKey := types.NamespacedName{Namespace: testNamespace, Name: serverName}
			stsLookupErr := k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{})
			Expect(errors.IsNotFound(stsLookupErr)).To(BeTrue())

			savesKey := types.NamespacedName{Namespace: testNamespace, Name: serverName + "-saves"}
			savesLookupErr := k8sClient.Get(ctx, savesKey, &corev1.PersistentVolumeClaim{})
			Expect(savesLookupErr).NotTo(HaveOccurred())

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))
			Expect(server.Status.ObservedGeneration).To(Equal(server.Generation))
			expectCondition(server, "Ready", metav1.ConditionFalse, "Suspended")
			expectCondition(server, "Progressing", metav1.ConditionFalse, "Suspended")
			expectCondition(server, "Suspended", metav1.ConditionTrue, "Suspended")

			By("not recreating the StatefulSet while suspended")

			result, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			stsLookupErr = k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{})
			Expect(errors.IsNotFound(stsLookupErr)).To(BeTrue())
			Expect(fakeAgent.stopCount()).To(Equal(1))
		})

		It("should report Pending while the resumed agent Pod is missing", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = true
			})

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))

			By("resuming the server before the agent Pod is there again")

			// envtest runs no StatefulSet controller, so the Pod of the
			// deleted StatefulSet does not come back on its own.
			Expect(k8sClient.Delete(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-0"},
			})).To(Succeed())

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = false
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhasePending))
			expectCondition(server, "Ready", metav1.ConditionFalse, "AgentUnavailable")
			expectCondition(server, "Progressing", metav1.ConditionTrue, "AgentUnavailable")
			expectCondition(server, "Suspended", metav1.ConditionFalse, "AgentUnavailable")
		})

		It("should keep the StatefulSet when the agent cannot be dialed", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			// The StatefulSet stays until the agent answered the stop call:
			// deleting it would signal the agent before it saved the world.
			reconciler.Dialer = &failingDialer{}

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = true
			})

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).To(MatchError(ContainSubstring("could not dial agent to stop the game")))

			Expect(fakeAgent.stopCount()).To(Equal(0))
			expectAgentStatefulSet(ctx, serverName, serverName+"-saves")

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).NotTo(Equal(koujouoanqounetv1.PhaseSuspended))
		})

		It("should delete the StatefulSet without a stop when the agent Pod is not ready", func() {
			// envtest runs no StatefulSet controller, so the ready Pod of
			// the setup is replaced by an unready one here.
			Expect(k8sClient.Delete(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-0"},
			})).To(Succeed())

			createUnreadyAgentPod(ctx, serverName)

			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = true
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// The Pod termination signals the agent, which saves on SIGTERM;
			// a stop call would wait for an RPC the Pod cannot answer yet.
			Expect(fakeAgent.stopCount()).To(Equal(0))

			stsKey := types.NamespacedName{Namespace: testNamespace, Name: serverName}
			Expect(errors.IsNotFound(k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{}))).To(BeTrue())

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))
		})

		It("should wait for a stop that outlives the reconcile deadline", func() {
			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())

			// The agent answers the stop only once the test releases it,
			// like an agent that drains for a long leave timeout first.
			hold := make(chan struct{})

			released := false

			releaseStop := func() {
				if !released {
					released = true

					close(hold)
				}
			}

			DeferCleanup(releaseStop)

			fakeAgent.setHoldStop(hold)
			DeferCleanup(func() { fakeAgent.setHoldStop(nil) })

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.Suspend = true
			})

			finished := make(chan struct{})
			done := make(chan error, 1)

			go func() {
				defer GinkgoRecover()
				defer close(finished)

				_, err := reconcileOnce(ctx, reconciler, serverName)
				done <- err
			}()

			// The stop call and the wait for it run under
			// context.WithoutCancel on purpose: a drain waits for the leave
			// timeout, which the user may set past the reconcile deadline of
			// controller-runtime. A reconcile that returned here would delete
			// the StatefulSet while the game still runs.
			Consistently(finished, testStopHoldWindow).ShouldNot(BeClosed())

			Expect(fakeAgent.stopCount()).To(Equal(0))

			releaseStop()

			Eventually(done, testStopDeadline).Should(Receive(BeNil()))

			Expect(fakeAgent.stopCount()).To(Equal(1))

			stsKey := types.NamespacedName{Namespace: testNamespace, Name: serverName}

			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{}))
			}, testStopDeadline, testProgressInterval).Should(BeTrue())
		})
	})

	Context("When the agent runs another version", func() {
		const (
			serverName           = "fsrv-upgrade"
			outdatedAgentVersion = "0.0.0-outdated"

			// expectedAgentChunkSize is the size of the chunks the
			// controller streams the agent binary in.
			expectedAgentChunkSize = 512 * 1024

			// testAgentBinaryTail is the size of the last chunk of the
			// test agent binary.
			testAgentBinaryTail = 12345
		)

		var (
			dialer *fakeAgentDialer
			binary []byte
		)

		BeforeEach(func() {
			fakeAgent.setAgentVersion(outdatedAgentVersion)

			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
			createReadyAgentPod(ctx, serverName)

			binary = make([]byte, 3*expectedAgentChunkSize+testAgentBinaryTail)
			for i := range binary {
				binary[i] = byte(i*7 + i/256)
			}

			reconciler.AgentBinaryPath = writeTestAgentBinary(binary)

			dialer = newRPCFakeAgentDialer(fakeAgent)
			reconciler.Dialer = dialer
		})

		AfterEach(func() {
			dialer.close()
			deleteTestObjects(ctx, serverName)
		})

		It("should stream the agent binary and continue with the upgraded agent", func() {
			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			upgrades := fakeAgent.agentUpgrades()
			Expect(upgrades).To(HaveLen(1))

			upgrade := upgrades[0]

			// The upgrade call carries the token of the Secret, or the agent
			// hands out no ByteStream.
			Expect(upgrade.token).To(Equal(
				string(fetchAgentTokenSecret(ctx, serverName).Data[resources.AgentTokenKey])))

			Expect(upgrade.binary).To(Equal(binary))
			Expect(upgrade.sizes).To(Equal([]int{
				expectedAgentChunkSize, expectedAgentChunkSize, expectedAgentChunkSize, testAgentBinaryTail,
			}))

			sum := sha256.Sum256(binary)
			Expect(upgrade.sha256).To(Equal(sum[:]))

			By("dialing the upgraded agent again after the exec dropped the connection")

			Expect(dialer.dialCount()).To(Equal(2))
			Expect(fakeAgent.currentAgentVersion()).To(Equal(version.Agent))

			By("continuing with the configuration of the upgraded agent")

			Expect(fakeAgent.configurations()).To(HaveLen(1))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			expectCondition(server, "Ready", metav1.ConditionTrue, "Running")

			By("not upgrading an agent of the current version again")

			_, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeAgent.agentUpgrades()).To(HaveLen(1))
			Expect(dialer.dialCount()).To(Equal(3))
		})

		It("should fail the reconcile when the agent rejects the binary", func() {
			fakeAgent.dropFirstChunk = true

			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).To(MatchError(ContainSubstring("did not accept the agent binary")))

			Expect(dialer.dialCount()).To(Equal(1))
			Expect(fakeAgent.configurations()).To(BeEmpty())
			Expect(fakeAgent.currentAgentVersion()).To(Equal(outdatedAgentVersion))
		})

		It("should fail the reconcile when the agent still runs another version after the upgrade", func() {
			fakeAgent.keepAgentVersion = true

			_, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).To(MatchError(ContainSubstring("still reports another version")))

			Expect(dialer.dialCount()).To(Equal(2))
			Expect(fakeAgent.configurations()).To(BeEmpty())
		})

		It("should not upgrade the agent of a terminating Pod", func() {
			markPodTerminating(ctx, serverName)

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))

			Expect(fakeAgent.agentUpgrades()).To(BeEmpty())
			Expect(dialer.dialCount()).To(Equal(1))
			Expect(fakeAgent.configurations()).To(HaveLen(1))
		})
	})

	Context("When a spec reference cannot be resolved", func() {
		const serverName = "fsrv-badref"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
			createReadyAgentPod(ctx, serverName)

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.GameConfig = &koujouoanqounetv1.GameConfigSpec{
					Config: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: serverName + "-config"},
						Key:                  configINIKey,
					},
					ServerWhitelist: nil,
				}
			})
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should report the missing reference and retry after the retry interval", func() {
			// A failing reconcile backs off exponentially, so the retry
			// would take minutes; the missing reference is not an error of
			// the controller but a state the user is about to fix.
			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseFailed))
			expectCondition(server, "Ready", metav1.ConditionFalse, "ReferencedResourceMissing")
			expectCondition(server, "Progressing", metav1.ConditionFalse, "ReferencedResourceMissing")
			Expect(fakeAgent.configurations()).To(BeEmpty())

			By("configuring the agent once the reference exists")

			createTestConfigMap(ctx, serverName+"-config")

			result, err = reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testPollInterval))
			Expect(fakeAgent.configurations()).To(HaveLen(1))

			server = fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseRunning))
			Expect(server.Status.ObservedConfigHash).NotTo(BeEmpty())
		})

		It("should report a missing Discord webhook Secret and retry", func() {
			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.GameConfig = nil
				spec.Notification = &koujouoanqounetv1.NotificationSpec{
					DiscordWebhookURL: nil,
					DiscordWebhookURLs: []corev1.SecretKeySelector{{
						LocalObjectReference: corev1.LocalObjectReference{Name: serverName + "-secrets"},
						Key:                  testDiscordWebhookKey,
					}},
				}
			})

			result, err := reconcileOnce(ctx, reconciler, serverName)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(testRetryInterval))

			server := fetchServer(ctx, serverName)
			Expect(server.Status.Phase).To(Equal(koujouoanqounetv1.PhaseFailed))
			expectCondition(server, "Ready", metav1.ConditionFalse, "ReferencedResourceMissing")
			expectCondition(server, "Progressing", metav1.ConditionFalse, "ReferencedResourceMissing")
			Expect(fakeAgent.configurations()).To(BeEmpty())
		})
	})

	Context("When the leave timeout is set", func() {
		const serverName = "fsrv-leave-timeout"

		BeforeEach(func() {
			createTestPVC(ctx, serverName+"-saves")
			createMinimalServer(ctx, serverName, serverName+"-saves")
		})

		AfterEach(func() {
			deleteTestObjects(ctx, serverName)
		})

		It("should reject a value above the maximum", func() {
			// The API server validates the CRD schema, so the write itself
			// has to fail: a drain that long could not finish inside the
			// termination grace period of the agent Pod.
			tooLong := int32(301)
			server := fetchServer(ctx, serverName)
			server.Spec.LeaveTimeoutSeconds = &tooLong

			err := k8sClient.Update(ctx, server)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an invalid value error, got: %v", err)
			Expect(fetchServer(ctx, serverName).Spec.LeaveTimeoutSeconds).NotTo(Equal(&tooLong))
		})

		It("should accept the maximum and default an omitted value", func() {
			atMaximum := int32(300)

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.LeaveTimeoutSeconds = &atMaximum
			})

			Expect(fetchServer(ctx, serverName).Spec.LeaveTimeoutSeconds).To(Equal(&atMaximum))

			updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
				spec.LeaveTimeoutSeconds = nil
			})

			server := fetchServer(ctx, serverName)
			Expect(server.Spec.LeaveTimeoutSeconds).NotTo(BeNil())
			Expect(*server.Spec.LeaveTimeoutSeconds).To(Equal(int32(60)))
		})
	})
})

// newTestReconciler returns a reconciler wired to the envtest client
// and the fake agent.
func newTestReconciler(agent *fakeAgentServer) *controller.FactorioServerReconciler {
	return &controller.FactorioServerReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    k8sClient.Scheme(),
		// testManagerNamespace stands in for the namespace of the manager
		// Deployment; envtest runs the reconciler in the test process.
		ManagerNamespace: testManagerNamespace,
		ControllerImage:  testControllerImage,
		AgentBinaryPath:  "",
		GameVersionResolver: &stubGameVersionResolver{
			version: testLatestGameVersion,
		},
		Dialer: &fakeAgentDialer{
			agent: agent,
		},
		HTTPClient:                newDiscardingHTTPClient(),
		Recorder:                  newFakeEventRecorder(),
		PollInterval:              testPollInterval,
		RetryInterval:             testRetryInterval,
		ConfigureProgressInterval: testProgressInterval,
	}
}

// reconcileOnce reconciles the named FactorioServer once.
func reconcileOnce(
	ctx context.Context,
	reconciler *controller.FactorioServerReconciler,
	name string,
) (ctrl.Result, error) {
	result, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: name},
	})
	if err != nil {
		return result, fmt.Errorf("reconcile of %s failed: %w", name, err)
	}

	return result, nil
}

// writeTestAgentBinary writes the stand-in of the controller's agent
// binary to a temporary file and returns its path. The file is removed
// when the test ends.
func writeTestAgentBinary(binary []byte) string {
	file, err := os.CreateTemp("", "koujouo-test-agent-*")
	Expect(err).NotTo(HaveOccurred())

	_, err = file.Write(binary)
	Expect(err).NotTo(HaveOccurred())
	Expect(file.Close()).To(Succeed())

	DeferCleanup(func() { Expect(os.Remove(file.Name())).To(Succeed()) })

	return file.Name()
}

// markPodTerminating gives the agent Pod of server a deletion timestamp.
// A finalizer keeps the Pod from disappearing, since no controller runs
// in envtest to remove it; it is removed when the test ends.
func markPodTerminating(ctx context.Context, serverName string) {
	key := types.NamespacedName{Namespace: testNamespace, Name: serverName + "-0"}

	pod := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())

	pod.Finalizers = []string{"koujouo.anqou.net/test"}
	Expect(k8sClient.Update(ctx, pod)).To(Succeed())

	Expect(k8sClient.Delete(ctx, pod)).To(Succeed())

	Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
	Expect(pod.DeletionTimestamp).NotTo(BeNil())

	DeferCleanup(func() {
		kept := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key, kept)).To(Succeed())

		kept.Finalizers = nil
		Expect(k8sClient.Update(ctx, kept)).To(Succeed())
	})
}

// fetchServer returns the named FactorioServer.
func fetchServer(ctx context.Context, name string) *koujouoanqounetv1.FactorioServer {
	server := &koujouoanqounetv1.FactorioServer{}

	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, server)).To(Succeed())

	return server
}

// fetchAgentTokenSecret returns the token Secret of the named
// FactorioServer.
func fetchAgentTokenSecret(ctx context.Context, serverName string) *corev1.Secret {
	secret := &corev1.Secret{}
	name := resources.AgentTokenSecretName(fetchServer(ctx, serverName))

	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, secret)).To(Succeed())

	return secret
}

// updateServerSpec updates the spec of the named FactorioServer.
func updateServerSpec(
	ctx context.Context,
	name string,
	mutate func(*koujouoanqounetv1.FactorioServerSpec),
) {
	server := fetchServer(ctx, name)
	mutate(&server.Spec)
	Expect(k8sClient.Update(ctx, server)).To(Succeed())
}

// createTestPVC creates the save data PersistentVolumeClaim.
func createTestPVC(ctx context.Context, name string) {
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")},
			},
		},
	}

	Expect(k8sClient.Create(ctx, claim)).To(Succeed())
}

// createTestConfigMap creates the game config ConfigMap.
func createTestConfigMap(ctx context.Context, name string) {
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		Data: map[string]string{
			"config.ini":            "[path]\nwrite-data=/var/lib/koujouo/write-data\n",
			"server-whitelist.json": `["player1"]`,
		},
	}

	Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
}

// createTestSecret creates the referenced Secret.
func createTestSecret(ctx context.Context, name string) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		StringData: map[string]string{
			testDiscordWebhookKey: testDiscordWebhookURL,
			"s3AccessKeyId":       "test-access-key-id",
			"s3SecretAccessKey":   "test-secret-access-key",
			"factorioUsername":    "test-username",
			"factorioToken":       "test-token",
		},
	}

	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
}

// updateTestConfigMapData changes one key of the named ConfigMap, like a
// user editing config.ini in place. The generation of the FactorioServer
// that refers to it does not change.
func updateTestConfigMapData(ctx context.Context, name, key, value string) {
	configMap := &corev1.ConfigMap{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, configMap)).To(Succeed())

	configMap.Data[key] = value
	Expect(k8sClient.Update(ctx, configMap)).To(Succeed())
}

// updateTestSecretData changes one key of the named Secret, like a
// credential rotation.
func updateTestSecretData(ctx context.Context, name, key, value string) {
	secret := &corev1.Secret{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, secret)).To(Succeed())

	secret.Data[key] = []byte(value)
	Expect(k8sClient.Update(ctx, secret)).To(Succeed())
}

// createMinimalServer creates a FactorioServer with only the required
// spec fields.
func createMinimalServer(ctx context.Context, name, pvcName string) {
	server := &koujouoanqounetv1.FactorioServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		Spec:       minimalServerSpec(testGameVersion, pvcName),
	}

	Expect(k8sClient.Create(ctx, server)).To(Succeed())
}

// minimalServerSpec returns a spec with only the required fields.
func minimalServerSpec(gameVersion, pvcName string) koujouoanqounetv1.FactorioServerSpec {
	return koujouoanqounetv1.FactorioServerSpec{
		GameVersion:                   gameVersion,
		SavePersistentVolumeClaimName: pvcName,
		Suspend:                       false,
		LeaveTimeoutSeconds:           nil,
		Agent:                         nil,
		GameConfig:                    nil,
		Notification:                  nil,
		Backup:                        nil,
		DownloadCredentials:           nil,
	}
}

// createFullServer creates a FactorioServer exercising every optional
// spec section. It expects the test ConfigMap and Secret to exist.
func createFullServer(ctx context.Context, name string) {
	server := &koujouoanqounetv1.FactorioServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		Spec:       fullServerSpec(name),
	}

	Expect(k8sClient.Create(ctx, server)).To(Succeed())
}

// fullServerSpec returns a spec exercising every optional section.
func fullServerSpec(name string) koujouoanqounetv1.FactorioServerSpec {
	configName := name + "-config"
	secretName := name + "-secrets"

	return koujouoanqounetv1.FactorioServerSpec{
		GameVersion:                   testGameVersion,
		SavePersistentVolumeClaimName: name + "-saves",
		Suspend:                       false,
		LeaveTimeoutSeconds:           new(int32(90)),
		Agent: &koujouoanqounetv1.AgentSpec{
			Resources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: name + "-registry"}},
		},
		GameConfig: &koujouoanqounetv1.GameConfigSpec{
			Config: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: configName},
				Key:                  configINIKey,
			},
			ServerWhitelist: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: configName},
				Key:                  "server-whitelist.json",
			},
		},
		Notification: &koujouoanqounetv1.NotificationSpec{
			DiscordWebhookURL: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  testDiscordWebhookKey,
			},
		},
		Backup: &koujouoanqounetv1.BackupSpec{
			EndpointURL: "https://s3.us-west-00.backblazeb2.com",
			Bucket:      "test-bucket",
			Credentials: &koujouoanqounetv1.S3Credentials{
				AccessKeyID: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
					Key:                  "s3AccessKeyId",
				},
				SecretAccessKey: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
					Key:                  "s3SecretAccessKey",
				},
			},
			RetentionCount:  new(int32(7)),
			IntervalSeconds: new(int32(120)),
		},
		DownloadCredentials: &koujouoanqounetv1.DownloadCredentialsSpec{
			Username: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  "factorioUsername",
			},
			Token: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  "factorioToken",
			},
		},
	}
}

// createReadyAgentPod creates the agent Pod of server with a ready
// status, standing in for the StatefulSet controller. It carries the
// template hash of the desired StatefulSet, as the StatefulSet controller
// copies the annotations of the pod template into the Pod.
func createReadyAgentPod(ctx context.Context, serverName string) {
	createAgentPod(ctx, serverName, true)
}

// createUnreadyAgentPod creates the agent Pod of server that has an IP
// but does not report the Ready condition yet, like a Pod the StatefulSet
// controller just started.
func createUnreadyAgentPod(ctx context.Context, serverName string) {
	createAgentPod(ctx, serverName, false)
}

// createAgentPod creates the agent Pod of server and reports whether it is
// ready.
func createAgentPod(ctx context.Context, serverName string, ready bool) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      serverName + "-0",
			Labels:    map[string]string{resources.FactorioServerLabelKey: serverName},
			Annotations: map[string]string{
				resources.TemplateHashAnnotation: podTemplateHashOf(ctx, serverName, testControllerImage),
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "agent", Image: testControllerImage}},
		},
	}

	Expect(k8sClient.Create(ctx, pod)).To(Succeed())

	readiness := corev1.ConditionFalse
	if ready {
		readiness = corev1.ConditionTrue
	}

	pod.Status.PodIP = "10.42.0.10"
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: readiness},
	}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// podTemplateHashOf returns the template hash of the StatefulSet the
// controller builds for the named server.
func podTemplateHashOf(ctx context.Context, serverName, controllerImage string) string {
	statefulSet, err := resources.BuildStatefulSet(fetchServer(ctx, serverName), controllerImage, k8sClient.Scheme())
	Expect(err).NotTo(HaveOccurred())

	hash, ok := statefulSet.Spec.Template.Annotations[resources.TemplateHashAnnotation]
	Expect(ok).To(BeTrue())

	return hash
}

// eventReasons returns the reasons the test recorder collected.
func eventReasons(reconciler *controller.FactorioServerReconciler) []string {
	recorder, ok := reconciler.Recorder.(*fakeEventRecorder)
	Expect(ok).To(BeTrue())

	return recorder.reasons
}

// deleteTestObjects removes the objects of one test server. envtest has
// no garbage collector, so children are deleted explicitly; deletes of
// absent objects are ignored.
func deleteTestObjects(ctx context.Context, serverName string) {
	_ = k8sClient.Delete(ctx, fetchServerQuietly(ctx, serverName))
	_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName},
	})
	_ = k8sClient.Delete(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-0"},
	})
	_ = k8sClient.Delete(ctx, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-agent"},
	})
	deleteTestPVC(ctx, serverName+"-saves")
	_ = k8sClient.Delete(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-config"},
	})
	_ = k8sClient.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-secrets"},
	})
	_ = k8sClient.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      serverName + "-agent-token",
		},
	})
}

// deleteTestPVC deletes the test PVC. The API server adds the
// pvc-protection finalizer, and envtest runs no controller to remove
// it, so the finalizer is stripped before deleting.
func deleteTestPVC(ctx context.Context, name string) {
	claim := &corev1.PersistentVolumeClaim{}

	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, claim)
	if err != nil {
		return
	}

	if len(claim.Finalizers) > 0 {
		claim.Finalizers = nil
		Expect(k8sClient.Update(ctx, claim)).To(Succeed())
	}

	_ = k8sClient.Delete(ctx, claim)
}

// fetchServerQuietly returns the named FactorioServer or an empty shell.
func fetchServerQuietly(ctx context.Context, name string) *koujouoanqounetv1.FactorioServer {
	server := &koujouoanqounetv1.FactorioServer{}

	_ = k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, server)

	return server
}

// expectAgentStatefulSet asserts the shape of the agent StatefulSet and
// returns it.
func expectAgentStatefulSet(ctx context.Context, serverName, pvcName string) *appsv1.StatefulSet {
	statefulSet := &appsv1.StatefulSet{}

	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: serverName}, statefulSet)
	Expect(err).NotTo(HaveOccurred())

	Expect(*statefulSet.Spec.Replicas).To(Equal(int32(1)))
	Expect(statefulSet.Spec.ServiceName).To(Equal(serverName))
	Expect(statefulSet.Spec.Selector.MatchLabels).To(HaveKeyWithValue(resources.FactorioServerLabelKey, serverName))
	Expect(statefulSet.Spec.Template.Labels).To(HaveKeyWithValue(resources.FactorioServerLabelKey, serverName))

	// The Pod has to carry the hash of this template, or the controller
	// would delete it on every reconcile.
	Expect(statefulSet.Spec.Template.Annotations).To(
		HaveKeyWithValue(resources.TemplateHashAnnotation, podTemplateHashOf(ctx, serverName, testControllerImage)))

	podSpec := statefulSet.Spec.Template.Spec
	Expect(*podSpec.TerminationGracePeriodSeconds).To(Equal(int64(expectedGracePeriodSeconds)))
	Expect(podSpec.AutomountServiceAccountToken).NotTo(BeNil())
	Expect(*podSpec.AutomountServiceAccountToken).To(BeFalse())
	Expect(podSpec.Containers).To(HaveLen(1))

	container := podSpec.Containers[0]
	Expect(container.Name).To(Equal(resources.AgentContainerName))
	Expect(container.Image).To(Equal(testControllerImage))
	Expect(container.Command).To(ConsistOf(resources.AgentCommand))
	Expect(container.Ports).To(HaveLen(2))
	expectAgentContainerPort(container.Ports[0], resources.GamePortName, expectedGameUDPPort, corev1.ProtocolUDP)
	expectAgentContainerPort(container.Ports[1], resources.AgentRPCPortName, expectedAgentRPCPort, corev1.ProtocolTCP)

	// The liveness probe proves the agent still serves its RPC: the
	// server answers while the game downloads and during a drain.
	expectAgentLivenessProbe(container.LivenessProbe)

	mountPaths := make([]string, 0, len(container.VolumeMounts))
	for _, mount := range container.VolumeMounts {
		mountPaths = append(mountPaths, mount.MountPath)
	}

	Expect(mountPaths).To(ConsistOf(
		resources.SavesMountPath, resources.AgentTokenMountPath))

	// The save, the agent state and the downloaded game builds share the
	// save PVC; the pod has no ephemeral volume.
	Expect(podSpec.Volumes).To(HaveLen(2))

	savesVolume := volumeByName(podSpec.Volumes, resources.SavesVolumeName)
	Expect(savesVolume.PersistentVolumeClaim).NotTo(BeNil())
	Expect(savesVolume.PersistentVolumeClaim.ClaimName).To(Equal(pvcName))

	// The agent reads its RPC token from the Secret the controller owns.
	tokenVolume := volumeByName(podSpec.Volumes, resources.AgentTokenVolumeName)
	Expect(tokenVolume.Secret).NotTo(BeNil())
	Expect(tokenVolume.Secret.SecretName).To(
		Equal(resources.AgentTokenSecretName(fetchServer(ctx, serverName))))

	owner := metav1.GetControllerOf(statefulSet)
	Expect(owner).NotTo(BeNil())
	Expect(owner.Kind).To(Equal("FactorioServer"))
	Expect(owner.Name).To(Equal(serverName))

	return statefulSet
}

// expectAgentContainerPort asserts the name, the number and the protocol
// of one container port.
func expectAgentContainerPort(port corev1.ContainerPort, name string, number int, protocol corev1.Protocol) {
	ExpectWithOffset(1, port.Name).To(Equal(name))
	ExpectWithOffset(1, port.ContainerPort).To(Equal(int32(number)))
	ExpectWithOffset(1, port.Protocol).To(Equal(protocol))
}

// expectAgentLivenessProbe asserts the TCP liveness probe of the agent
// RPC port.
func expectAgentLivenessProbe(probe *corev1.Probe) {
	ExpectWithOffset(1, probe).NotTo(BeNil())
	ExpectWithOffset(1, probe.TCPSocket).NotTo(BeNil())
	ExpectWithOffset(1, probe.TCPSocket.Port.String()).To(Equal(resources.AgentRPCPortName))
	ExpectWithOffset(1, probe.InitialDelaySeconds).To(Equal(int32(expectedAgentLivenessDelay)))
	ExpectWithOffset(1, probe.PeriodSeconds).To(Equal(int32(expectedAgentLivenessPeriod)))
	ExpectWithOffset(1, probe.TimeoutSeconds).To(Equal(int32(expectedAgentLivenessTimeout)))
	ExpectWithOffset(1, probe.FailureThreshold).To(Equal(int32(expectedAgentLivenessFailures)))
}

// expectAgentNetworkPolicy asserts the presence and the ownership of the
// agent NetworkPolicy of server and returns it.
func expectAgentNetworkPolicy(ctx context.Context, serverName string) *networkingv1.NetworkPolicy {
	networkPolicy := &networkingv1.NetworkPolicy{}

	key := types.NamespacedName{Namespace: testNamespace, Name: serverName + "-agent"}
	Expect(k8sClient.Get(ctx, key, networkPolicy)).To(Succeed())

	owner := metav1.GetControllerOf(networkPolicy)
	Expect(owner).NotTo(BeNil())
	Expect(owner.Kind).To(Equal("FactorioServer"))
	Expect(owner.Name).To(Equal(serverName))

	return networkPolicy
}

// expectCondition asserts the state and reason of one status condition.
func expectCondition(
	server *koujouoanqounetv1.FactorioServer,
	conditionType string,
	status metav1.ConditionStatus,
	reason string,
) {
	condition := meta.FindStatusCondition(server.Status.Conditions, conditionType)
	ExpectWithOffset(1, condition).NotTo(BeNil())
	ExpectWithOffset(1, condition.Status).To(Equal(status))
	ExpectWithOffset(1, condition.Reason).To(Equal(reason))
}

// volumeByName returns the volume with the given name.
func volumeByName(volumes []corev1.Volume, name string) corev1.Volume {
	for _, volume := range volumes {
		if volume.Name == name {
			return volume
		}
	}

	Fail("no volume named " + name)

	return corev1.Volume{}
}

// volumeMountByName returns the volume mount with the given name.
func volumeMountByName(mounts []corev1.VolumeMount, name string) corev1.VolumeMount {
	for _, mount := range mounts {
		if mount.Name == name {
			return mount
		}
	}

	Fail("no volume mount named " + name)

	return corev1.VolumeMount{}
}

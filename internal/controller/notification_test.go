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
	"io"
	"net/http"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo DSL imports are the framework convention.
	. "github.com/onsi/gomega"    //nolint:revive // Gomega DSL imports are the framework convention.

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	koujouoanqounetv1 "github.com/ushitora-anqou/koujouo/api/v1"
	"github.com/ushitora-anqou/koujouo/internal/controller"
)

// testNotificationWindow is how long a test watches for a notification
// that must not arrive.
const testNotificationWindow = 200 * time.Millisecond

// recordedWebhookPost is one Discord webhook request a test captured.
type recordedWebhookPost struct {
	url         string
	body        string
	contentType string
}

// recordingRoundTripper answers webhook posts in memory and records them,
// so the controller tests never send a request over the network.
type recordingRoundTripper struct {
	mutex  sync.Mutex
	status int
	byURL  map[string]int
	posts  []recordedWebhookPost
}

// newRecordingRoundTripper returns a transport answering with status.
func newRecordingRoundTripper(status int) *recordingRoundTripper {
	return &recordingRoundTripper{status: status}
}

// RoundTrip records the request and answers with the configured status.
func (t *recordingRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte

	if request.Body != nil {
		var err error

		body, err = io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
	}

	t.mutex.Lock()
	t.posts = append(t.posts, recordedWebhookPost{
		url:         request.URL.String(),
		body:        string(body),
		contentType: request.Header.Get("Content-Type"),
	})
	t.mutex.Unlock()

	return &http.Response{
		StatusCode: t.statusFor(request.URL.String()),
		Body:       http.NoBody,
		Header:     http.Header{},
		Request:    request,
	}, nil
}

// statusFor returns the configured status of the webhook URL.
func (t *recordingRoundTripper) statusFor(webhookURL string) int {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	if status, ok := t.byURL[webhookURL]; ok {
		return status
	}

	return t.status
}

// recorded returns the captured webhook posts.
func (t *recordingRoundTripper) recorded() []recordedWebhookPost {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	return append([]recordedWebhookPost{}, t.posts...)
}

// newDiscardingHTTPClient returns a client answering every webhook post
// with 204 without touching the network.
func newDiscardingHTTPClient() *http.Client {
	return &http.Client{Transport: newRecordingRoundTripper(http.StatusNoContent)}
}

var _ = Describe("FactorioServer suspension notifications", func() {
	const serverName = "fsrv-notify-suspend"

	var (
		fakeAgent  *fakeAgentServer
		reconciler *controller.FactorioServerReconciler
		transport  *recordingRoundTripper
	)

	BeforeEach(func() {
		transport = newRecordingRoundTripper(http.StatusNoContent)
		fakeAgent = newFakeAgentServer()
		reconciler = newTestReconciler(fakeAgent)
		reconciler.HTTPClient = &http.Client{Transport: transport}

		createTestPVC(ctx, serverName+"-saves")
		createTestConfigMap(ctx, serverName+"-config")
		createTestSecret(ctx, serverName+"-secrets")
		createFullServer(ctx, serverName)
		createReadyAgentPod(ctx, serverName)
	})

	AfterEach(func() {
		deleteTestObjects(ctx, serverName)
	})

	It("should post Server suspended once after deleting the StatefulSet", func() {
		_, err := reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeAgent.configurations()).To(HaveLen(1))
		Expect(transport.recorded()).To(BeEmpty())

		By("reconciling the active server again")

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())
		Expect(transport.recorded()).To(BeEmpty())

		By("suspending the server")

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() []recordedWebhookPost {
			return transport.recorded()
		}, testStopDeadline, testProgressInterval).Should(HaveLen(1))

		post := transport.recorded()[0]
		Expect(post.url).To(Equal(testDiscordWebhookURL))
		Expect(post.body).To(Equal(testDiscordSuspendedBody))
		Expect(post.contentType).To(Equal(testDiscordContentType))

		stsKey := types.NamespacedName{Namespace: testNamespace, Name: serverName}
		Expect(errors.IsNotFound(k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{}))).To(BeTrue())
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))

		By("reconciling the already suspended server again")

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		Consistently(func() []recordedWebhookPost {
			return transport.recorded()
		}, testNotificationWindow, testProgressInterval).Should(HaveLen(1))
	})

	It("should post Server suspended to every configured webhook", func() {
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

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() []recordedWebhookPost {
			return transport.recorded()
		}, testStopDeadline, testProgressInterval).Should(HaveLen(2))

		Expect(transport.recorded()).To(ConsistOf(
			recordedWebhookPost{
				url:         testDiscordWebhookURL,
				body:        testDiscordSuspendedBody,
				contentType: testDiscordContentType,
			},
			recordedWebhookPost{
				url:         testDiscordWebhookURLTwo,
				body:        testDiscordSuspendedBody,
				contentType: testDiscordContentType,
			},
		))
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))
	})

	It("should keep suspending when one webhook rejects the notification", func() {
		transport.byURL = map[string]int{
			testDiscordWebhookURL: http.StatusBadRequest,
		}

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

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() []recordedWebhookPost {
			return transport.recorded()
		}, testStopDeadline, testProgressInterval).Should(HaveLen(2))

		Expect(transport.recorded()).To(ContainElement(recordedWebhookPost{
			url:         testDiscordWebhookURLTwo,
			body:        testDiscordSuspendedBody,
			contentType: testDiscordContentType,
		}))
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))
	})

	It("should not post when the server has no notification configuration", func() {
		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Notification = nil
		})

		_, err := reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))

		Consistently(func() []recordedWebhookPost {
			return transport.recorded()
		}, testNotificationWindow, testProgressInterval).Should(BeEmpty())
	})

	It("should not post when the webhook URL is empty", func() {
		_, err := reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		updateTestSecretData(ctx, serverName+"-secrets", testDiscordWebhookKey, "")

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))

		Consistently(func() []recordedWebhookPost {
			return transport.recorded()
		}, testNotificationWindow, testProgressInterval).Should(BeEmpty())
	})

	It("should keep suspending when the webhook rejects the notification", func() {
		transport.status = http.StatusBadRequest

		_, err := reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		stsKey := types.NamespacedName{Namespace: testNamespace, Name: serverName}
		Expect(errors.IsNotFound(k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{}))).To(BeTrue())
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))

		Eventually(func() []recordedWebhookPost {
			return transport.recorded()
		}, testStopDeadline, testProgressInterval).Should(HaveLen(1))
	})

	It("should keep suspending when the notification Secret is missing", func() {
		_, err := reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: serverName + "-secrets"},
		})).To(Succeed())

		updateServerSpec(ctx, serverName, func(spec *koujouoanqounetv1.FactorioServerSpec) {
			spec.Suspend = true
		})

		_, err = reconcileOnce(ctx, reconciler, serverName)
		Expect(err).NotTo(HaveOccurred())

		stsKey := types.NamespacedName{Namespace: testNamespace, Name: serverName}
		Expect(errors.IsNotFound(k8sClient.Get(ctx, stsKey, &appsv1.StatefulSet{}))).To(BeTrue())
		Expect(fetchServer(ctx, serverName).Status.Phase).To(Equal(koujouoanqounetv1.PhaseSuspended))

		Consistently(func() []recordedWebhookPost {
			return transport.recorded()
		}, testNotificationWindow, testProgressInterval).Should(BeEmpty())
	})
})

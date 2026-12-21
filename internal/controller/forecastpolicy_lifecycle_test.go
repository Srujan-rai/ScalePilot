package controller

import (
	"context"
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	autoscalingv1alpha1 "github.com/srujan-rai/scalepilot/api/v1alpha1"
	"github.com/srujan-rai/scalepilot/pkg/forecast"
)

// constForecaster predicts a fixed value and records the step it was asked for.
type constForecaster struct {
	value    float64
	lastStep *time.Duration
}

func (c constForecaster) Train(context.Context, []forecast.DataPoint) (*forecast.ModelParams, error) {
	return &forecast.ModelParams{Algorithm: "Const", TrainedAt: time.Now()}, nil
}

func (c constForecaster) Predict(_ context.Context, horizon, step time.Duration) (*forecast.ForecastResult, error) {
	if c.lastStep != nil {
		*c.lastStep = step
	}
	n := int(horizon / step)
	pts := make([]forecast.DataPoint, n)
	for i := range pts {
		pts[i] = forecast.DataPoint{Timestamp: time.Now(), Value: c.value}
	}
	return &forecast.ForecastResult{PredictedValues: pts, ConfidenceUpper: pts, ConfidenceLower: pts}, nil
}

func (c constForecaster) LoadParams(*forecast.ModelParams) error { return nil }
func (c constForecaster) Name() string                           { return "Const" }

// rangeQuerier returns a fixed series for training.
type rangeQuerier struct{ data []forecast.DataPoint }

func (q rangeQuerier) RangeQuery(context.Context, string, time.Time, time.Time, time.Duration) ([]forecast.DataPoint, error) {
	return q.data, nil
}
func (q rangeQuerier) InstantQuery(context.Context, string) (float64, error) { return 0, nil }

var _ = Describe("ForecastPolicy minReplicas lifecycle", func() {
	const (
		ns      = "default"
		polName = "lifecycle-forecast"
		hpaName = "lifecycle-hpa"
	)
	ctx := context.Background()
	polKey := types.NamespacedName{Name: polName, Namespace: ns}
	hpaKey := types.NamespacedName{Name: hpaName, Namespace: ns}

	var policy *autoscalingv1alpha1.ForecastPolicy

	BeforeEach(func() {
		policy = &autoscalingv1alpha1.ForecastPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: polName, Namespace: ns},
			Spec: autoscalingv1alpha1.ForecastPolicySpec{
				TargetDeployment: autoscalingv1alpha1.TargetDeploymentRef{Name: "web"},
				TargetHPA:        autoscalingv1alpha1.TargetHPARef{Name: hpaName},
				MetricSource: autoscalingv1alpha1.PrometheusMetricSource{
					Address:         "http://prometheus:9090",
					Query:           "rps",
					HistoryDuration: "1d",
					StepInterval:    "5m",
				},
				Algorithm:              autoscalingv1alpha1.ForecastAlgorithmARIMA,
				LeadTimeMinutes:        5,
				RetrainIntervalMinutes: 30,
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		// Mark the model fresh so Reconcile does not spawn background training,
		// whose concurrent status writes would race with the assertions below.
		policy.Status.LastTrainedAt = ptr.To(metav1.Now())
		Expect(k8sClient.Status().Update(ctx, policy)).To(Succeed())

		hpa := &autoscalingv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: hpaName, Namespace: ns},
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"},
				MinReplicas:    ptr.To[int32](2),
				MaxReplicas:    20,
			},
		}
		Expect(k8sClient.Create(ctx, hpa)).To(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &autoscalingv1alpha1.ForecastPolicy{ObjectMeta: metav1.ObjectMeta{Name: polName, Namespace: ns}})
		_ = k8sClient.Delete(ctx, &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: hpaName, Namespace: ns}})
		_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: modelConfigMapName(polName), Namespace: ns}})
	})

	It("raises minReplicas ahead of a spike and restores the baseline afterwards", func() {
		model, err := json.Marshal(forecast.ModelParams{Algorithm: "Const", TrainedAt: time.Now(), StepSeconds: 300})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: modelConfigMapName(polName), Namespace: ns},
			Data:       map[string]string{"model": string(model)},
		})).To(Succeed())

		var step time.Duration
		reconcileWith := func(value float64) {
			r := &ForecastPolicyReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				ForecasterFactory: func(autoscalingv1alpha1.ForecastPolicySpec) (forecast.Forecaster, error) {
					return constForecaster{value: value, lastStep: &step}, nil
				},
			}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: polKey})
			Expect(err).NotTo(HaveOccurred())
		}
		getHPA := func() autoscalingv2.HorizontalPodAutoscaler {
			var h autoscalingv2.HorizontalPodAutoscaler
			Expect(k8sClient.Get(ctx, hpaKey, &h)).To(Succeed())
			return h
		}

		By("predicting a spike")
		reconcileWith(6)
		Expect(step).To(Equal(5*time.Minute), "prediction must use the training step")
		h := getHPA()
		Expect(*h.Spec.MinReplicas).To(Equal(int32(6)))
		Expect(h.Annotations).To(HaveKeyWithValue(annotationBaselineMinReplicas, "2"))

		By("capping a larger spike at the HPA maximum without losing the baseline")
		reconcileWith(30)
		h = getHPA()
		Expect(*h.Spec.MinReplicas).To(Equal(h.Spec.MaxReplicas))
		Expect(h.Annotations).To(HaveKeyWithValue(annotationBaselineMinReplicas, "2"))

		By("predicting quiet traffic after the spike")
		reconcileWith(1)
		h = getHPA()
		Expect(*h.Spec.MinReplicas).To(Equal(int32(2)))
		Expect(h.Annotations).NotTo(HaveKey(annotationBaselineMinReplicas))

		var updated autoscalingv1alpha1.ForecastPolicy
		Expect(k8sClient.Get(ctx, polKey, &updated)).To(Succeed())
		cond := findCondition(updated.Status.Conditions, string(autoscalingv1alpha1.ForecastConditionPatchApplied))
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("Restored"))
	})

	It("does not lower minReplicas while a ClusterScaleProfile blackout is active", func() {
		model, err := json.Marshal(forecast.ModelParams{Algorithm: "Const", TrainedAt: time.Now(), StepSeconds: 300})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: modelConfigMapName(polName), Namespace: ns},
			Data:       map[string]string{"model": string(model)},
		})).To(Succeed())

		By("simulating an earlier forecast raise from 2 to 6")
		var h autoscalingv2.HorizontalPodAutoscaler
		Expect(k8sClient.Get(ctx, hpaKey, &h)).To(Succeed())
		h.Spec.MinReplicas = ptr.To[int32](6)
		h.Annotations = map[string]string{annotationBaselineMinReplicas: "2"}
		Expect(k8sClient.Update(ctx, &h)).To(Succeed())

		By("activating a blackout window")
		blackout := &autoscalingv1alpha1.ClusterScaleProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "lifecycle-blackout"},
			Spec:       autoscalingv1alpha1.ClusterScaleProfileSpec{MaxSurgePercent: 50},
		}
		Expect(k8sClient.Create(ctx, blackout)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, blackout) })
		blackout.Status.ActiveBlackout = true
		blackout.Status.ActiveBlackoutName = "freeze"
		Expect(k8sClient.Status().Update(ctx, blackout)).To(Succeed())

		By("predicting quiet traffic, which would normally restore the baseline")
		r := &ForecastPolicyReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			ForecasterFactory: func(autoscalingv1alpha1.ForecastPolicySpec) (forecast.Forecaster, error) {
				return constForecaster{value: 1}, nil
			},
		}
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: polKey})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, hpaKey, &h)).To(Succeed())
		Expect(*h.Spec.MinReplicas).To(Equal(int32(6)))
		Expect(h.Annotations).To(HaveKeyWithValue(annotationBaselineMinReplicas, "2"))
	})

	It("rebuilds a missing model even when the last training timestamp is fresh", func() {
		r := &ForecastPolicyReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			MetricQuerierFactory: func(string) (MetricQuerier, error) {
				return rangeQuerier{}, nil
			},
			ForecasterFactory: func(autoscalingv1alpha1.ForecastPolicySpec) (forecast.Forecaster, error) {
				return constForecaster{}, nil
			},
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: polKey})
		Expect(err).NotTo(HaveOccurred())
		key := types.NamespacedName{Name: modelConfigMapName(polName), Namespace: ns}
		Eventually(func() error {
			return k8sClient.Get(ctx, key, &corev1.ConfigMap{})
		}, 5*time.Second).Should(Succeed())
	})

	It("writes the model ConfigMap owned by the policy with the training step", func() {
		var created autoscalingv1alpha1.ForecastPolicy
		Expect(k8sClient.Get(ctx, polKey, &created)).To(Succeed())

		data := make([]forecast.DataPoint, 100)
		for i := range data {
			data[i] = forecast.DataPoint{Timestamp: time.Now(), Value: float64(10 + i%7)}
		}
		r := &ForecastPolicyReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			MetricQuerierFactory: func(string) (MetricQuerier, error) {
				return rangeQuerier{data: data}, nil
			},
		}
		r.trainModelAsync(ctx, created)

		var cm corev1.ConfigMap
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: modelConfigMapName(polName), Namespace: ns}, &cm)).To(Succeed())
		Expect(cm.OwnerReferences).To(HaveLen(1))
		Expect(cm.OwnerReferences[0].UID).To(Equal(created.UID))
		Expect(*cm.OwnerReferences[0].Controller).To(BeTrue())

		var params forecast.ModelParams
		Expect(json.Unmarshal([]byte(cm.Data["model"]), &params)).To(Succeed())
		Expect(params.StepSeconds).To(Equal(int64(300)))
	})
})

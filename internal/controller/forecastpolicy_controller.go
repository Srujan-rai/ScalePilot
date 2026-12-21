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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/srujan-rai/scalepilot/api/v1alpha1"
	"github.com/srujan-rai/scalepilot/pkg/forecast"
	scalepilotmetrics "github.com/srujan-rai/scalepilot/pkg/metrics"
)

// MetricQuerier is the interface the ForecastPolicy reconciler uses to
// fetch time-series data. Defined here (consumer side) per Go convention.
type MetricQuerier interface {
	RangeQuery(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]forecast.DataPoint, error)
	InstantQuery(ctx context.Context, query string) (float64, error)
}

// ForecasterFactory creates a Forecaster from a ForecastPolicy spec.
type ForecasterFactory func(spec autoscalingv1alpha1.ForecastPolicySpec) (forecast.Forecaster, error)

// ForecastPolicyReconciler reconciles a ForecastPolicy object.
// On each cycle it:
//  1. Checks if the model needs retraining (background goroutine writes ConfigMap)
//  2. Loads cached model from ConfigMap
//  3. Runs prediction for the lead-time horizon
//  4. Patches HPA minReplicas if a spike is predicted
type ForecastPolicyReconciler struct {
	client.Client
	Scheme               *runtime.Scheme
	Clock                Clock
	ForecasterFactory    ForecasterFactory
	MetricQuerierFactory func(address string) (MetricQuerier, error)
	Recorder             record.EventRecorder
	// trainMu and training guard against overlapping trainModelAsync goroutines
	// for the same policy while a run is still in flight.
	trainMu     sync.Mutex
	trainingNow map[string]struct{}
}

// reasonTrainingFailed is the Error condition reason when async training fails
// (distinct from ModelNotReady so we do not overwrite the message on requeue).
const reasonTrainingFailed = "TrainingFailed"

//+kubebuilder:rbac:groups=autoscaling.scalepilot.io,resources=forecastpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=autoscaling.scalepilot.io,resources=forecastpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=autoscaling.scalepilot.io,resources=forecastpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile loads the cached forecast model, runs prediction, and patches
// the target HPA's minReplicas ahead of predicted traffic spikes.
func (r *ForecastPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var policy autoscalingv1alpha1.ForecastPolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	clk := r.Clock
	if clk == nil {
		clk = realClock{}
	}
	now := clk.Now()

	needsRetrain := policy.Status.LastTrainedAt == nil ||
		now.Sub(policy.Status.LastTrainedAt.Time) > time.Duration(policy.Spec.RetrainIntervalMinutes)*time.Minute

	if needsRetrain && r.startTraining(req.String(), &policy) {
		logger.Info("triggered background model retraining")
	}

	// Load the cached model from ConfigMap.
	cmName := modelConfigMapName(policy.Name)
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{Name: cmName, Namespace: policy.Namespace}, &cm); err != nil {
		if errors.IsNotFound(err) {
			// A deleted model cannot be used even if its training timestamp is fresh.
			if !needsRetrain {
				r.startTraining(req.String(), &policy)
			}
			// Preserve a prior TrainingFailed status message instead of replacing it
			// with generic ModelNotReady on every requeue.
			for i := range policy.Status.Conditions {
				c := policy.Status.Conditions[i]
				if c.Type == string(autoscalingv1alpha1.ForecastConditionError) && c.Reason == reasonTrainingFailed {
					logger.Info("model ConfigMap missing after training failure; will retry",
						"configmap", cmName, "message", c.Message)
					return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
				}
			}
			logger.Info("model ConfigMap not found, waiting for training to complete", "configmap", cmName)
			return r.updateStatusError(ctx, &policy, "ModelNotReady", "waiting for initial model training"), nil
		}
		return ctrl.Result{}, fmt.Errorf("fetching model ConfigMap %s: %w", cmName, err)
	}

	// Parse model params from ConfigMap.
	modelJSON, ok := cm.Data["model"]
	if !ok {
		return r.updateStatusError(ctx, &policy, "ModelCorrupted", "ConfigMap missing 'model' key"), nil
	}

	var params forecast.ModelParams
	if err := json.Unmarshal([]byte(modelJSON), &params); err != nil {
		return r.updateStatusError(ctx, &policy, "ModelCorrupted", fmt.Sprintf("failed to parse model: %v", err)), nil
	}

	forecaster, err := r.newForecaster(policy.Spec)
	if err != nil {
		return r.updateStatusError(ctx, &policy, "InvalidConfig", err.Error()), nil
	}

	if err := forecaster.LoadParams(&params); err != nil {
		return r.updateStatusError(ctx, &policy, "ModelLoadFailed", err.Error()), nil
	}

	// Run prediction for the lead-time window at the model's training step.
	step := predictionStep(&params, policy.Spec)
	horizon := predictionHorizon(time.Duration(policy.Spec.LeadTimeMinutes)*time.Minute, step)
	result, err := forecaster.Predict(ctx, horizon, step)
	if err != nil {
		return r.updateStatusError(ctx, &policy, "PredictionFailed", err.Error()), nil
	}

	// Peak over lead window: point forecast or upper confidence bound.
	peakValue := forecast.PeakOverHorizon(result, policy.Spec.UseUpperConfidenceBound)

	predictedReplicas, err := forecast.ReplicasFromForecastPeak(
		peakValue,
		policy.Spec.TargetMetricValuePerReplica,
		policy.Spec.MaxReplicaCap,
	)
	if err != nil {
		return r.updateStatusError(ctx, &policy, "InvalidConfig", err.Error()), nil
	}

	// Fetch the target HPA (autoscaling/v2 — matches modern clusters and KEDA-managed HPAs).
	var hpa autoscalingv2.HorizontalPodAutoscaler
	hpaKey := types.NamespacedName{Name: policy.Spec.TargetHPA.Name, Namespace: policy.Namespace}
	if err := r.Get(ctx, hpaKey, &hpa); err != nil {
		return r.updateStatusError(ctx, &policy, "HPANotFound", fmt.Sprintf("HPA %s not found: %v", hpaKey, err)), nil
	}

	currentMin := int32(1)
	if hpa.Spec.MinReplicas != nil {
		currentMin = *hpa.Spec.MinReplicas
	}
	// Preserve the forecast in status, but never request an invalid HPA minimum.
	plan := planMinReplicas(currentMin, hpa.Annotations, min(predictedReplicas, hpa.Spec.MaxReplicas))
	_, hasBaseline := hpa.Annotations[annotationBaselineMinReplicas]

	// Check cluster-wide scaling policy (blackouts, global dry-run).
	guard := &ScaleGuard{Reader: r.Client}
	scalePolicy := guard.Check(ctx)

	dryRun := policy.Spec.DryRun || scalePolicy.GlobalDryRun
	suppressReason := scalePolicy.ShouldSuppress()

	if suppressReason != "" {
		logger.Info("scaling suppressed by ClusterScaleProfile",
			"reason", suppressReason,
			"predictedReplicas", predictedReplicas)
	}

	// skip is why a wanted change was not applied. Blackouts and dry-run freeze
	// both directions; the scale-up guard only gates raises.
	wantChange := plan.Raise || plan.Lower

	skip := ""
	var guardDetail string
	switch {
	case wantChange && dryRun:
		skip = "dry_run"
	case wantChange && scalePolicy.Blocked:
		skip = "profile"
	case plan.Raise && policy.Spec.ScaleUpGuard != nil:
		allow, _, detail, err := r.evaluateScaleUpGuard(ctx, &policy)
		if err != nil {
			return r.updateStatusError(ctx, &policy, "ScaleUpGuardError", err.Error()), nil
		}
		if !allow {
			skip = "guard"
			guardDetail = detail
		}
	}
	applied := wantChange && skip == ""
	// A leftover baseline annotation would make a later manual minReplicas
	// edit look like a forecast raise, so drop it once it is no longer needed.
	// Only on no-change cycles: when a change was skipped (blackout, dry-run)
	// the HPA must stay exactly as it is.
	staleBaseline := hasBaseline && !plan.KeepBaseline && !wantChange && !dryRun && !scalePolicy.Blocked

	if applied || staleBaseline {
		if err := r.applyMinReplicas(ctx, &hpa, plan); err != nil {
			return ctrl.Result{}, fmt.Errorf("patching HPA %s minReplicas: %w", hpaKey, err)
		}
	}

	r.recordScaleOutcome(ctx, &policy, hpaKey, plan, currentMin, peakValue, applied, skip, suppressReason)

	// Update status.
	nowMeta := metav1.NewTime(now)
	trainedAt := metav1.NewTime(params.TrainedAt)
	policy.Status.LastTrainedAt = &trainedAt
	policy.Status.CurrentPrediction = fmt.Sprintf("%.2f", peakValue)
	policy.Status.PredictedMinReplicas = &predictedReplicas
	policy.Status.ActiveMinReplicas = hpa.Spec.MinReplicas
	policy.Status.ModelConfigMap = cmName

	readyCondition := metav1.Condition{
		Type:               string(autoscalingv1alpha1.ForecastConditionModelReady),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: policy.Generation,
		LastTransitionTime: nowMeta,
		Reason:             "ModelLoaded",
		Message:            fmt.Sprintf("Model %s loaded, RMSE=%.4f", forecaster.Name(), params.RMSE),
	}
	setCondition(&policy.Status.Conditions, readyCondition)

	patchCondition := scaleOutcomeCondition(plan, currentMin, applied, skip, guardDetail, suppressReason)
	patchCondition.ObservedGeneration = policy.Generation
	patchCondition.LastTransitionTime = nowMeta
	setCondition(&policy.Status.Conditions, patchCondition)

	// Clear any error condition.
	clearErrorCondition(&policy.Status.Conditions, policy.Generation, nowMeta)

	if err := r.Status().Update(ctx, &policy); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating ForecastPolicy status: %w", err)
	}

	jitter := time.Duration(rand.Int63n(int64(20 * time.Second)))
	return ctrl.Result{RequeueAfter: 50*time.Second + jitter}, nil
}

// trainingFetchTimeout bounds Prometheus range queries and model fitting so a
// stuck network call cannot leave trainingNow locked forever (no more training).
const trainingFetchTimeout = 5 * time.Minute

// trainModelAsync fetches metric history from Prometheus, trains the forecast
// model, and writes the serialized parameters to a ConfigMap. This runs in a
// background goroutine so the reconcile loop never blocks on training.
func (r *ForecastPolicyReconciler) trainModelAsync(ctx context.Context, policy autoscalingv1alpha1.ForecastPolicy) {
	logger := ctrl.Log.WithName("trainer").WithValues("policy", policy.Name, "namespace", policy.Namespace)
	policyKey := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}

	ctx, cancel := context.WithTimeout(ctx, trainingFetchTimeout)
	defer cancel()

	forecaster, err := r.newForecaster(policy.Spec)
	if err != nil {
		logger.Error(err, "failed to create forecaster")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("forecaster: %v", err))
		return
	}

	mqFactory := r.MetricQuerierFactory
	if mqFactory == nil {
		err := fmt.Errorf("no MetricQuerierFactory configured")
		logger.Error(err, "cannot fetch training data")
		r.reportTrainingFailure(policyKey, err.Error())
		return
	}

	querier, err := mqFactory(policy.Spec.MetricSource.Address)
	if err != nil {
		logger.Error(err, "failed to create metric querier")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("prometheus client: %v", err))
		return
	}

	historyDur := parseDurationShorthand(policy.Spec.MetricSource.HistoryDuration)
	stepInterval := trainingStep(policy.Spec)

	now := time.Now()
	data, err := querier.RangeQuery(ctx, policy.Spec.MetricSource.Query,
		now.Add(-historyDur), now, stepInterval)
	if err != nil {
		logger.Error(err, "failed to query prometheus for training data")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("prometheus range query: %v", err))
		return
	}

	filtered := data[:0]
	for _, dp := range data {
		if !math.IsNaN(dp.Value) && !math.IsInf(dp.Value, 0) {
			filtered = append(filtered, dp)
		}
	}
	if removed := len(data) - len(filtered); removed > 0 {
		logger.Info("filtered non-finite values from training data", "removed", removed)
	}
	data = filtered

	params, err := forecaster.Train(ctx, data)
	if err != nil {
		logger.Error(err, "failed to train model")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("train: %v", err))
		return
	}

	params.StepSeconds = int64(stepInterval / time.Second)

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		logger.Error(err, "failed to serialize model params")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("serialize model: %v", err))
		return
	}

	// Write to ConfigMap.
	cmName := modelConfigMapName(policy.Name)
	var cm corev1.ConfigMap
	cmKey := types.NamespacedName{Name: cmName, Namespace: policy.Namespace}

	if err := r.Get(ctx, cmKey, &cm); err != nil {
		if errors.IsNotFound(err) {
			cm = corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cmName,
					Namespace: policy.Namespace,
					Labels: map[string]string{
						"app.kubernetes.io/managed-by": "scalepilot",
						"scalepilot.io/forecast-model": policy.Name,
					},
				},
				Data: map[string]string{
					"model": string(paramsJSON),
				},
			}
			if err := r.setModelOwner(&policy, &cm); err != nil {
				logger.Error(err, "failed to set owner on model ConfigMap")
				r.reportTrainingFailure(policyKey, fmt.Sprintf("owner reference: %v", err))
				return
			}
			if err := r.Create(ctx, &cm); err != nil {
				logger.Error(err, "failed to create model ConfigMap")
				r.reportTrainingFailure(policyKey, fmt.Sprintf("create ConfigMap: %v", err))
				return
			}
			logger.Info("created model ConfigMap", "configmap", cmName, "rmse", params.RMSE)
			if r.Recorder != nil {
				r.Recorder.Eventf(&policy, corev1.EventTypeNormal, "ModelTrained",
					"Trained %s; wrote ConfigMap %s (RMSE=%.4f)", forecaster.Name(), cmName, params.RMSE)
			}
			scalepilotmetrics.ForecastTrainingTotal.WithLabelValues("success").Inc()
			return
		}
		logger.Error(err, "failed to fetch model ConfigMap")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("get ConfigMap: %v", err))
		return
	}

	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["model"] = string(paramsJSON)
	// Adopt ConfigMaps written by versions that did not set an owner.
	if err := r.setModelOwner(&policy, &cm); err != nil {
		logger.Error(err, "failed to set owner on model ConfigMap")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("owner reference: %v", err))
		return
	}
	if err := r.Update(ctx, &cm); err != nil {
		logger.Error(err, "failed to update model ConfigMap")
		r.reportTrainingFailure(policyKey, fmt.Sprintf("update ConfigMap: %v", err))
		return
	}
	logger.Info("updated model ConfigMap", "configmap", cmName, "rmse", params.RMSE)
	if r.Recorder != nil {
		r.Recorder.Eventf(&policy, corev1.EventTypeNormal, "ModelRetrained",
			"Retrained %s; updated ConfigMap %s (RMSE=%.4f)", forecaster.Name(), cmName, params.RMSE)
	}
	scalepilotmetrics.ForecastTrainingTotal.WithLabelValues("success").Inc()
}

// reportTrainingFailure writes a ForecastPolicy status error so kubectl users
// see why training did not produce a model (not only controller logs).
func (r *ForecastPolicyReconciler) reportTrainingFailure(key types.NamespacedName, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var pol autoscalingv1alpha1.ForecastPolicy
	if err := r.Get(ctx, key, &pol); err != nil {
		ctrl.Log.Error(err, "reportTrainingFailure: get ForecastPolicy", "key", key)
		return
	}
	nowMeta := metav1.NewTime(time.Now())
	errCondition := metav1.Condition{
		Type:               string(autoscalingv1alpha1.ForecastConditionError),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: pol.Generation,
		LastTransitionTime: nowMeta,
		Reason:             reasonTrainingFailed,
		Message:            message,
	}
	setCondition(&pol.Status.Conditions, errCondition)
	if err := r.Status().Update(ctx, &pol); err != nil {
		ctrl.Log.Error(err, "reportTrainingFailure: status update", "key", key)
		return
	}
	scalepilotmetrics.ForecastTrainingTotal.WithLabelValues("failure").Inc()
	if r.Recorder != nil {
		r.Recorder.Eventf(&pol, corev1.EventTypeWarning, reasonTrainingFailed, "%s", message)
	}
}

func (r *ForecastPolicyReconciler) updateStatusError(ctx context.Context, policy *autoscalingv1alpha1.ForecastPolicy, reason, message string) ctrl.Result {
	logger := log.FromContext(ctx)

	nowMeta := metav1.NewTime(time.Now())
	errCondition := metav1.Condition{
		Type:               string(autoscalingv1alpha1.ForecastConditionError),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: policy.Generation,
		LastTransitionTime: nowMeta,
		Reason:             reason,
		Message:            message,
	}
	setCondition(&policy.Status.Conditions, errCondition)

	if err := r.Status().Update(ctx, policy); err != nil {
		logger.Error(err, "failed to update error status")
	}

	return ctrl.Result{RequeueAfter: 30 * time.Second}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ForecastPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&autoscalingv1alpha1.ForecastPolicy{}).
		// Owned model ConfigMaps: reconcile as soon as training writes a model
		// instead of waiting for the next periodic requeue.
		Owns(&corev1.ConfigMap{}).
		Complete(r)
}

// setModelOwner makes the policy the controller owner of its model ConfigMap
// so the ConfigMap is garbage-collected when the policy is deleted.
func (r *ForecastPolicyReconciler) setModelOwner(policy *autoscalingv1alpha1.ForecastPolicy, cm *corev1.ConfigMap) error {
	if r.Scheme == nil {
		return fmt.Errorf("reconciler Scheme is nil")
	}
	return controllerutil.SetControllerReference(policy, cm, r.Scheme)
}

// applyMinReplicas merge-patches only minReplicas and the baseline annotation,
// so it does not clobber fields other controllers (e.g. KEDA) manage on the HPA.
func (r *ForecastPolicyReconciler) applyMinReplicas(ctx context.Context, hpa *autoscalingv2.HorizontalPodAutoscaler, plan minReplicasPlan) error {
	base := hpa.DeepCopy()
	target := plan.Target
	hpa.Spec.MinReplicas = &target
	if plan.KeepBaseline {
		if hpa.Annotations == nil {
			hpa.Annotations = map[string]string{}
		}
		hpa.Annotations[annotationBaselineMinReplicas] = strconv.Itoa(int(plan.Baseline))
	} else {
		delete(hpa.Annotations, annotationBaselineMinReplicas)
	}
	return r.Patch(ctx, hpa, client.MergeFrom(base))
}

func modelConfigMapName(policyName string) string {
	return fmt.Sprintf("scalepilot-model-%s", policyName)
}

// evaluateScaleUpGuard returns allow=false when the instant query is strictly greater than maxMetricValue.
func (r *ForecastPolicyReconciler) evaluateScaleUpGuard(ctx context.Context, policy *autoscalingv1alpha1.ForecastPolicy) (allow bool, value float64, detail string, err error) {
	g := policy.Spec.ScaleUpGuard
	if g == nil {
		return true, 0, "", nil
	}
	if r.MetricQuerierFactory == nil {
		return false, 0, "", fmt.Errorf("metric querier not configured")
	}
	addr := strings.TrimSpace(g.Address)
	if addr == "" {
		addr = policy.Spec.MetricSource.Address
	}
	q, err := r.MetricQuerierFactory(addr)
	if err != nil {
		return false, 0, "", err
	}
	val, err := q.InstantQuery(ctx, g.Query)
	if err != nil {
		return false, 0, "", err
	}
	maxVal, err := strconv.ParseFloat(strings.TrimSpace(g.MaxMetricValue), 64)
	if err != nil {
		return false, 0, "", fmt.Errorf("parse scaleUpGuard.maxMetricValue: %w", err)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || math.IsNaN(maxVal) || math.IsInf(maxVal, 0) {
		return false, 0, "", fmt.Errorf("scale-up guard requires a finite observation and threshold")
	}
	if val > maxVal {
		return false, val, fmt.Sprintf("instant query value %.6g > max %.6g", val, maxVal), nil
	}
	return true, val, "", nil
}

func (r *ForecastPolicyReconciler) newForecaster(spec autoscalingv1alpha1.ForecastPolicySpec) (forecast.Forecaster, error) {
	if r.ForecasterFactory != nil {
		return r.ForecasterFactory(spec)
	}
	return defaultForecasterFactory(spec)
}

// defaultForecasterFactory creates a Forecaster from the policy spec using
// the built-in ARIMA and HoltWinters implementations.
func defaultForecasterFactory(spec autoscalingv1alpha1.ForecastPolicySpec) (forecast.Forecaster, error) {
	switch spec.Algorithm {
	case autoscalingv1alpha1.ForecastAlgorithmARIMA:
		p, d, q := 2, 1, 1
		if spec.ARIMAParams != nil {
			p = spec.ARIMAParams.P
			d = spec.ARIMAParams.D
			q = spec.ARIMAParams.Q
		}
		return forecast.NewARIMA(forecast.ARIMAConfig{P: p, D: d, Q: q}), nil

	case autoscalingv1alpha1.ForecastAlgorithmHoltWinters:
		cfg := forecast.HoltWintersConfig{
			Alpha:           0.3,
			Beta:            0.1,
			Gamma:           0.2,
			SeasonalPeriods: 24,
		}
		if spec.HoltWintersParams != nil {
			if v, err := strconv.ParseFloat(spec.HoltWintersParams.Alpha, 64); err != nil {
				return nil, fmt.Errorf("parsing holtWintersParams.alpha %q: %w", spec.HoltWintersParams.Alpha, err)
			} else {
				cfg.Alpha = v
			}
			if v, err := strconv.ParseFloat(spec.HoltWintersParams.Beta, 64); err != nil {
				return nil, fmt.Errorf("parsing holtWintersParams.beta %q: %w", spec.HoltWintersParams.Beta, err)
			} else {
				cfg.Beta = v
			}
			if v, err := strconv.ParseFloat(spec.HoltWintersParams.Gamma, 64); err != nil {
				return nil, fmt.Errorf("parsing holtWintersParams.gamma %q: %w", spec.HoltWintersParams.Gamma, err)
			} else {
				cfg.Gamma = v
			}
			cfg.SeasonalPeriods = spec.HoltWintersParams.SeasonalPeriods
		}
		return forecast.NewHoltWinters(cfg), nil

	default:
		return nil, fmt.Errorf("unsupported algorithm: %s", spec.Algorithm)
	}
}

// parseDurationShorthand converts shorthand durations like "7d", "24h", "30m" to time.Duration.
func parseDurationShorthand(s string) time.Duration {
	if len(s) == 0 {
		return time.Hour
	}

	unit := s[len(s)-1]
	numStr := s[:len(s)-1]
	num, err := strconv.Atoi(numStr)
	if err != nil {
		return time.Hour
	}

	switch unit {
	case 's':
		return time.Duration(num) * time.Second
	case 'm':
		return time.Duration(num) * time.Minute
	case 'h':
		return time.Duration(num) * time.Hour
	case 'd':
		return time.Duration(num) * 24 * time.Hour
	default:
		return time.Hour
	}
}

// clearErrorCondition sets the Error condition to False.
func clearErrorCondition(conditions *[]metav1.Condition, generation int64, now metav1.Time) {
	cleared := metav1.Condition{
		Type:               string(autoscalingv1alpha1.ForecastConditionError),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             "Cleared",
		Message:            "No errors",
	}
	setCondition(conditions, cleared)
}

// defaultTrainingStep is the range-query resolution used when
// spec.metricSource.stepInterval is unset.
const defaultTrainingStep = 5 * time.Minute

// trainingStep returns the range-query step used to build training data.
func trainingStep(spec autoscalingv1alpha1.ForecastPolicySpec) time.Duration {
	if spec.MetricSource.StepInterval == "" {
		return defaultTrainingStep
	}
	return parseDurationShorthand(spec.MetricSource.StepInterval)
}

// predictionStep returns the interval one model step represents. Models are
// sequence models: predicting at any other step silently rescales the horizon
// (e.g. 1m steps on a 5m-trained model forecast 5x further ahead than asked).
func predictionStep(params *forecast.ModelParams, spec autoscalingv1alpha1.ForecastPolicySpec) time.Duration {
	if params.StepSeconds > 0 {
		return time.Duration(params.StepSeconds) * time.Second
	}
	return trainingStep(spec)
}

// predictionHorizon rounds lead up to a whole number of steps (minimum one),
// so a lead time shorter than the training step still yields a forecast.
func predictionHorizon(lead, step time.Duration) time.Duration {
	n := (lead + step - 1) / step
	if n < 1 {
		n = 1
	}
	return n * step
}

// annotationBaselineMinReplicas records the HPA's own minReplicas before
// ScalePilot first raised it, so the value can be restored once the predicted
// spike has passed.
const annotationBaselineMinReplicas = "scalepilot.io/baseline-min-replicas"

// minReplicasPlan is the outcome of planMinReplicas.
type minReplicasPlan struct {
	Target       int32 // minReplicas the HPA should have
	Baseline     int32 // the HPA's own minReplicas, without forecast influence
	Raise        bool  // Target > current
	Lower        bool  // Target < current, only when ScalePilot raised it earlier
	KeepBaseline bool  // baseline annotation must be present after applying
}

// planMinReplicas decides the HPA minReplicas for a forecast. Target is
// max(baseline, predicted): it rises ahead of spikes and falls back toward the
// baseline after them, but never below what the user configured.
func planMinReplicas(currentMin int32, annotations map[string]string, predicted int32) minReplicasPlan {
	baseline := currentMin
	raisedBefore := false
	if v, ok := annotations[annotationBaselineMinReplicas]; ok {
		if n, err := strconv.ParseInt(v, 10, 32); err == nil && n >= 1 && n <= int64(currentMin) {
			baseline = int32(n)
			raisedBefore = true
		}
	}
	target := baseline
	if predicted > target {
		target = predicted
	}
	return minReplicasPlan{
		Target:       target,
		Baseline:     baseline,
		Raise:        target > currentMin,
		Lower:        raisedBefore && target < currentMin,
		KeepBaseline: target > baseline,
	}
}

// scaleOutcomeCondition builds the PatchApplied condition describing what
// happened to the HPA's minReplicas this cycle.
func scaleOutcomeCondition(plan minReplicasPlan, currentMin int32, applied bool, skip, guardDetail, suppressReason string) metav1.Condition {
	c := metav1.Condition{
		Type:   string(autoscalingv1alpha1.ForecastConditionPatchApplied),
		Status: metav1.ConditionFalse,
	}
	switch {
	case applied && plan.Raise:
		c.Status = metav1.ConditionTrue
		c.Reason = "Patched"
		c.Message = fmt.Sprintf("HPA minReplicas set to %d (was %d)", plan.Target, currentMin)
	case applied && plan.Lower:
		c.Status = metav1.ConditionTrue
		c.Reason = "Restored"
		c.Message = fmt.Sprintf("HPA minReplicas lowered to %d (was %d, baseline %d)", plan.Target, currentMin, plan.Baseline)
	case skip == "guard":
		c.Reason = "ScaleUpGuardBlocked"
		c.Message = guardDetail
	case skip == "dry_run":
		c.Reason = "DryRun"
		c.Message = fmt.Sprintf("Would set minReplicas to %d (current %d)", plan.Target, currentMin)
	case skip == "profile":
		c.Reason = "ScalingSuppressed"
		c.Message = fmt.Sprintf("Would set minReplicas to %d; suppressed: %s", plan.Target, suppressReason)
	default:
		c.Reason = "NoChangeNeeded"
		c.Message = fmt.Sprintf("Current minReplicas %d is sufficient", currentMin)
	}
	return c
}

// startTraining launches trainModelAsync for the policy unless a run for the
// same key is already in flight. It reports whether a new run was started.
func (r *ForecastPolicyReconciler) startTraining(key string, policy *autoscalingv1alpha1.ForecastPolicy) bool {
	r.trainMu.Lock()
	defer r.trainMu.Unlock()
	if r.trainingNow == nil {
		r.trainingNow = make(map[string]struct{})
	}
	if _, busy := r.trainingNow[key]; busy {
		return false
	}
	r.trainingNow[key] = struct{}{}
	policyCopy := policy.DeepCopy()
	go func() {
		defer func() {
			r.trainMu.Lock()
			delete(r.trainingNow, key)
			r.trainMu.Unlock()
		}()
		r.trainModelAsync(context.Background(), *policyCopy)
	}()
	return true
}

// recordScaleOutcome emits metrics, an event and a log line for this cycle's
// minReplicas decision.
func (r *ForecastPolicyReconciler) recordScaleOutcome(ctx context.Context, policy *autoscalingv1alpha1.ForecastPolicy,
	hpaKey types.NamespacedName, plan minReplicasPlan, currentMin int32, peakValue float64,
	applied bool, skip, suppressReason string) {
	logger := log.FromContext(ctx)
	if applied {
		outcome, eventReason := "applied", "HPAMinReplicasPatched"
		if plan.Lower {
			outcome, eventReason = "restored", "HPAMinReplicasRestored"
		}
		scalepilotmetrics.ForecastHPAPatchesTotal.WithLabelValues(outcome).Inc()
		if r.Recorder != nil {
			r.Recorder.Eventf(policy, corev1.EventTypeNormal, eventReason,
				"Set HPA %s/%s minReplicas from %d to %d (predicted peak %.2f, baseline %d)",
				hpaKey.Namespace, hpaKey.Name, currentMin, plan.Target, peakValue, plan.Baseline)
		}
		logger.Info("patched HPA minReplicas",
			"hpa", hpaKey,
			"from", currentMin,
			"to", plan.Target,
			"baseline", plan.Baseline,
			"leadTimeMinutes", policy.Spec.LeadTimeMinutes)
	} else if plan.Raise || plan.Lower {
		scalepilotmetrics.ForecastHPAPatchesTotal.WithLabelValues("skipped_" + skip).Inc()
		logger.Info("skipped changing HPA minReplicas",
			"hpa", hpaKey,
			"from", currentMin,
			"to", plan.Target,
			"skip", skip,
			"profileReason", suppressReason)
	}
}

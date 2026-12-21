package controller

import (
	"testing"
	"time"

	autoscalingv1alpha1 "github.com/srujan-rai/scalepilot/api/v1alpha1"
	"github.com/srujan-rai/scalepilot/pkg/forecast"
)

func TestPredictionStep(t *testing.T) {
	tests := []struct {
		name   string
		params forecast.ModelParams
		spec   string
		want   time.Duration
	}{
		{"from model params", forecast.ModelParams{StepSeconds: 300}, "1m", 5 * time.Minute},
		{"legacy model falls back to spec", forecast.ModelParams{}, "2m", 2 * time.Minute},
		{"legacy model, no spec step, uses training default", forecast.ModelParams{}, "", 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := autoscalingv1alpha1.ForecastPolicySpec{
				MetricSource: autoscalingv1alpha1.PrometheusMetricSource{StepInterval: tt.spec},
			}
			if got := predictionStep(&tt.params, spec); got != tt.want {
				t.Errorf("predictionStep() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPredictionHorizon(t *testing.T) {
	tests := []struct {
		lead, step, want time.Duration
	}{
		{5 * time.Minute, 5 * time.Minute, 5 * time.Minute},
		{3 * time.Minute, 5 * time.Minute, 5 * time.Minute}, // lead shorter than one step still yields one step
		{7 * time.Minute, 5 * time.Minute, 10 * time.Minute},
		{10 * time.Minute, time.Minute, 10 * time.Minute},
	}
	for _, tt := range tests {
		if got := predictionHorizon(tt.lead, tt.step); got != tt.want {
			t.Errorf("predictionHorizon(%v, %v) = %v, want %v", tt.lead, tt.step, got, tt.want)
		}
	}
}

func TestPlanMinReplicas(t *testing.T) {
	ann := func(v string) map[string]string { return map[string]string{annotationBaselineMinReplicas: v} }

	tests := []struct {
		name        string
		current     int32
		annotations map[string]string
		predicted   int32
		want        minReplicasPlan
	}{
		{
			name:    "spike predicted: raise and record baseline",
			current: 2, predicted: 6,
			want: minReplicasPlan{Target: 6, Baseline: 2, Raise: true, KeepBaseline: true},
		},
		{
			name:    "prediction below user min, never raised: leave alone",
			current: 4, predicted: 2,
			want: minReplicasPlan{Target: 4, Baseline: 4},
		},
		{
			name:    "spike passed: restore to baseline and drop annotation",
			current: 6, annotations: ann("2"), predicted: 1,
			want: minReplicasPlan{Target: 2, Baseline: 2, Lower: true},
		},
		{
			name:    "spike shrinking: lower partway, keep baseline",
			current: 6, annotations: ann("2"), predicted: 4,
			want: minReplicasPlan{Target: 4, Baseline: 2, Lower: true, KeepBaseline: true},
		},
		{
			name:    "already raised and steady: no change",
			current: 6, annotations: ann("2"), predicted: 6,
			want: minReplicasPlan{Target: 6, Baseline: 2, KeepBaseline: true},
		},
		{
			name:    "raise further while already raised",
			current: 6, annotations: ann("2"), predicted: 9,
			want: minReplicasPlan{Target: 9, Baseline: 2, Raise: true, KeepBaseline: true},
		},
		{
			name:    "manual reduction below the saved baseline supersedes it",
			current: 2, annotations: ann("8"), predicted: 1,
			want: minReplicasPlan{Target: 2, Baseline: 2},
		},
		{
			name:    "corrupt annotation treated as absent",
			current: 6, annotations: ann("abc"), predicted: 1,
			want: minReplicasPlan{Target: 6, Baseline: 6},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := planMinReplicas(tt.current, tt.annotations, tt.predicted); got != tt.want {
				t.Errorf("planMinReplicas() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

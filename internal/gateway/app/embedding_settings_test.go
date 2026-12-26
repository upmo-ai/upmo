package app

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

type embeddingSettingsFake struct {
	log       *[]string
	running   bool
	candidate error
	started   error
	estimate  EmbeddingEstimate
}

func (f embeddingSettingsFake) EmbeddingSetting(context.Context, Caller) (EmbeddingSetting, error) {
	return EmbeddingSetting{}, nil
}

func (f embeddingSettingsFake) EmbeddingRunning(context.Context, Caller) (bool, error) {
	*f.log = append(*f.log, "running")
	return f.running, nil
}

func (f embeddingSettingsFake) EmbeddingCandidate(context.Context, Caller, EmbeddingInput) (EmbeddingAccount, error) {
	*f.log = append(*f.log, "candidate")
	return f.estimate.Account, f.candidate
}

func (f embeddingSettingsFake) EmbeddingEstimate(context.Context, Caller, EmbeddingInput) (EmbeddingEstimate, error) {
	return f.estimate, nil
}

func (f embeddingSettingsFake) StartEmbeddingReindex(context.Context, Caller, EmbeddingInput) error {
	*f.log = append(*f.log, "start")
	return f.started
}

func TestEmbeddingSettingsStartOrder(t *testing.T) {
	var log []string
	store := embeddingSettingsFake{log: &log, estimate: EmbeddingEstimate{Account: EmbeddingAccount{ID: "018f3b2c-7a10-7c4a-8e11-a00000000001"}}}
	service := EmbeddingSettings{
		Store: store,
		Allow: func(context.Context, string) (string, error) { return "settings:manage", nil },
		Test: func(context.Context, string, string, string) error {
			log = append(log, "test")
			return nil
		},
	}
	err := service.Start(context.Background(), "018f3b2c-7a10-7c4a-8e11-a0000000000a", EmbeddingInput{AccountID: "018f3b2c-7a10-7c4a-8e11-a00000000001", Model: "next"})
	if err != nil || !reflect.DeepEqual(log, []string{"running", "candidate", "test", "start"}) {
		t.Fatalf("Start = %v, calls=%v, want nil and [running candidate test start]", err, log)
	}
}

func TestEmbeddingSettingsInputUsesRunes(t *testing.T) {
	var log []string
	service := EmbeddingSettings{Store: embeddingSettingsFake{log: &log}, Allow: func(context.Context, string) (string, error) { return "settings:manage", nil }}
	_, err := service.Estimate(context.Background(), "018f3b2c-7a10-7c4a-8e11-a0000000000a", EmbeddingInput{AccountID: "018f3b2c-7a10-7c4a-8e11-a00000000001", Model: strings.Repeat("界", 121)})
	var invalid domain.Invalid
	if !errors.As(err, &invalid) || string(invalid) != "invalid embedding setting" {
		t.Fatalf("Estimate = %v, want invalid embedding setting", err)
	}
}

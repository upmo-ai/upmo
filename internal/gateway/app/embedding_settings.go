package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// embeddingTestTimeout is longer than the gateway's own limit on a test call
// and shorter than the time a server has to answer.
const embeddingTestTimeout = 12 * time.Second

var (
	ErrEmbeddingForbidden = errors.New("gateway: embedding settings need settings:manage")
	ErrEmbeddingRunning   = errors.New("gateway: embedding reindex is already running")
	ErrEmbeddingAccount   = errors.New("gateway: embedding account refused")
	ErrEmbeddingTest      = errors.New("gateway: embedding test is not configured")
)

// EmbeddingAccount is the account safe to show in the embedding setting.
type EmbeddingAccount struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	House    bool   `json:"house"`
	PlanKind string `json:"-"`
	Adapter  string `json:"-"`
	BaseURL  string `json:"-"`
}

// EmbeddingSetting is the selected model and its most recent reindex.
type EmbeddingSetting struct {
	Account   *EmbeddingAccount `json:"account"`
	Model     string            `json:"model"`
	CanChange bool              `json:"can_change"`
	Reindex   any               `json:"reindex"`
}

// EmbeddingInput names one candidate account and model.
type EmbeddingInput struct {
	AccountID string
	Model     string
}

// EmbeddingEstimate is the raw count and price inputs returned by the store.
type EmbeddingEstimate struct {
	Chunks  int64
	Facts   int64
	Bytes   int64
	Account EmbeddingAccount
	Pricing CallPricing
}

// EmbeddingTestError marks the provider test so HTTP can keep its fixed status
// mapping separate from an internal store failure.
type EmbeddingTestError struct{ Err error }

func (e EmbeddingTestError) Error() string { return e.Err.Error() }

func (e EmbeddingTestError) Unwrap() error { return e.Err }

// EmbeddingSettingsStore performs the row-security reads and the audited start.
type EmbeddingSettingsStore interface {
	EmbeddingSetting(ctx context.Context, who Caller) (EmbeddingSetting, error)
	EmbeddingRunning(ctx context.Context, who Caller) (bool, error)
	EmbeddingCandidate(ctx context.Context, who Caller, in EmbeddingInput) (EmbeddingAccount, error)
	EmbeddingEstimate(ctx context.Context, who Caller, in EmbeddingInput) (EmbeddingEstimate, error)
	StartEmbeddingReindex(ctx context.Context, who Caller, in EmbeddingInput) error
}

// EmbeddingSettings is the use case behind the embedding setting routes.
type EmbeddingSettings struct {
	Store EmbeddingSettingsStore
	Allow func(context.Context, string) (string, error)
	Test  func(context.Context, string, string, string) error
}

func (s EmbeddingSettings) caller(ctx context.Context, user string) (Caller, error) {
	if s.Store == nil {
		return Caller{}, fmt.Errorf("gateway: no embedding settings store")
	}
	who := Caller{User: user}
	if s.Allow != nil {
		allow, err := s.Allow(ctx, user)
		if err != nil {
			return Caller{}, fmt.Errorf("gateway: embedding permissions: %w", err)
		}
		who.Allow = allow
	}
	return who, nil
}

func cleanEmbeddingInput(in EmbeddingInput) (EmbeddingInput, error) {
	in.Model = strings.TrimSpace(in.Model)
	if _, err := uuid.Parse(in.AccountID); err != nil || in.Model == "" || utf8.RuneCountInString(in.Model) > 120 {
		return EmbeddingInput{}, domain.Invalid("invalid embedding setting")
	}
	return in, nil
}

// MayChange refuses a person without settings:manage before their input is read.
func (s EmbeddingSettings) MayChange(ctx context.Context, user string) error {
	who, err := s.caller(ctx, user)
	if err == nil && !who.mayShare() {
		err = ErrEmbeddingForbidden
	}
	return err
}

// Get reads the setting for any signed-in person.
func (s EmbeddingSettings) Get(ctx context.Context, user string) (EmbeddingSetting, error) {
	who, err := s.caller(ctx, user)
	if err != nil {
		return EmbeddingSetting{}, err
	}
	return s.Store.EmbeddingSetting(ctx, who)
}

// Estimate validates an allowed candidate, then returns its reindex cost.
func (s EmbeddingSettings) Estimate(ctx context.Context, user string, in EmbeddingInput) (map[string]any, error) {
	who, err := s.caller(ctx, user)
	if err != nil {
		return nil, err
	}
	if !who.mayShare() {
		return nil, ErrEmbeddingForbidden
	}
	in, err = cleanEmbeddingInput(in)
	if err != nil {
		return nil, err
	}
	estimate, err := s.Store.EmbeddingEstimate(ctx, who, in)
	if err != nil {
		return nil, err
	}
	tokens := (estimate.Bytes + 3) / 4
	price := domain.ResolveCallCost(domain.CallPriceInput{
		PlanKind:          estimate.Account.PlanKind,
		Model:             in.Model,
		Usage:             domain.Usage{Input: int(tokens), Arrived: true},
		Override:          estimate.Pricing.Override,
		ProviderList:      estimate.Pricing.ProviderList,
		Catalog:           estimate.Pricing.Catalog,
		CatalogFound:      estimate.Pricing.CatalogFound,
		CrossProvider:     estimate.Pricing.CrossProvider,
		ZeroCostAllowed:   estimate.Pricing.ZeroCostAllowed,
		EstimateRate:      estimate.Pricing.EstimateRate,
		EstimateRateKnown: estimate.Pricing.EstimateRateKnown,
	})
	return map[string]any{
		"chunks":         estimate.Chunks,
		"facts":          estimate.Facts,
		"tokens":         tokens,
		"cost_micro_usd": price.CostMicroUSD,
		"cost_source":    price.Source,
		"account":        estimate.Account,
	}, nil
}

// Start checks the candidate before its provider call, then starts and audits
// the reindex only after the call succeeds.
func (s EmbeddingSettings) Start(ctx context.Context, user string, in EmbeddingInput) error {
	who, err := s.caller(ctx, user)
	if err != nil {
		return err
	}
	if !who.mayShare() {
		return ErrEmbeddingForbidden
	}
	in, err = cleanEmbeddingInput(in)
	if err != nil {
		return err
	}
	running, err := s.Store.EmbeddingRunning(ctx, who)
	if err != nil {
		return err
	}
	if running {
		return ErrEmbeddingRunning
	}
	if _, err := s.Store.EmbeddingCandidate(ctx, who, in); err != nil {
		return err
	}
	if s.Test == nil {
		return ErrEmbeddingTest
	}
	test, cancel := context.WithTimeout(ctx, embeddingTestTimeout)
	defer cancel()
	if err := s.Test(test, user, in.AccountID, in.Model); err != nil {
		return EmbeddingTestError{Err: err}
	}
	return s.Store.StartEmbeddingReindex(ctx, who, in)
}

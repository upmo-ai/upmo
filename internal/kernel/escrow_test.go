package kernel

import (
	"errors"
	"math"
	"testing"
)

func int64Ptr(v int64) *int64 { return &v }

func TestCheckRootBudget(t *testing.T) {
	if err := CheckRootBudget(1, DefaultMaxBudgetMicroUSD); err != nil {
		t.Fatal(err)
	}
	if err := CheckRootBudget(DefaultMaxBudgetMicroUSD, DefaultMaxBudgetMicroUSD); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []int64{0, -1, DefaultMaxBudgetMicroUSD + 1} {
		if err := CheckRootBudget(bad, DefaultMaxBudgetMicroUSD); !errors.Is(err, ErrBudget) {
			t.Fatalf("CheckRootBudget(%d) = %v, want %v", bad, err, ErrBudget)
		}
	}
}

func TestRemainingAndAvailable(t *testing.T) {
	if got := Remaining(5_000_000, 1_250_000); got != 3_750_000 {
		t.Fatalf("Remaining = %d, want 3750000", got)
	}
	if got := Remaining(1_000, 1_500); got != 0 {
		t.Fatalf("Remaining over = %d, want 0", got)
	}
	e := Escrow{BudgetMicroUSD: 10 * MicroUSDPerDollar, HeldMicroUSD: 3 * MicroUSDPerDollar, SpentMicroUSD: 2 * MicroUSDPerDollar}
	if got := e.Available(); got != 5*MicroUSDPerDollar {
		t.Fatalf("Available = %d, want %d", got, 5*MicroUSDPerDollar)
	}
	e.Paused = true
	if got := e.Available(); got != 0 {
		t.Fatalf("Available while paused = %d, want 0", got)
	}
}

func TestAllocateAndReleaseChildEscrow(t *testing.T) {
	parent := Escrow{BudgetMicroUSD: 100 * MicroUSDPerDollar, SpentMicroUSD: 20 * MicroUSDPerDollar}
	nextParent, child, err := AllocateChild(parent, 50*MicroUSDPerDollar, DefaultMaxBudgetMicroUSD)
	if err != nil {
		t.Fatal(err)
	}
	if nextParent.HeldMicroUSD != 50*MicroUSDPerDollar || child.BudgetMicroUSD != 50*MicroUSDPerDollar {
		t.Fatalf("parent=%+v child=%+v", nextParent, child)
	}
	if _, _, err := AllocateChild(nextParent, 31*MicroUSDPerDollar, DefaultMaxBudgetMicroUSD); !errors.Is(err, ErrBudget) {
		t.Fatalf("over-allocation err = %v, want %v", err, ErrBudget)
	}
	released, err := ReleaseChild(nextParent, 50*MicroUSDPerDollar)
	if err != nil {
		t.Fatal(err)
	}
	if released.HeldMicroUSD != 0 {
		t.Fatalf("held after release = %d, want 0", released.HeldMicroUSD)
	}
	if _, err := ReleaseChild(released, 1); !errors.Is(err, ErrEscrow) {
		t.Fatalf("over-release err = %v, want %v", err, ErrEscrow)
	}
}

func TestResolveRunChargeEstimatesUnknownProviderCostOnBudgetedRun(t *testing.T) {
	price := TokenPrice{
		InputMicroUSDPerMTok:     int64Ptr(3_000_000),  // $3 / MTok
		OutputMicroUSDPerMTok:    int64Ptr(15_000_000), // $15 / MTok
		CacheReadMicroUSDPerMTok: int64Ptr(300_000),    // $0.30 / MTok
	}
	usage := TokenUsage{
		InputTokens:     1_000,
		OutputTokens:    200,
		CacheReadTokens: 2_000,
	}
	// Expected: 1000*3 + 200*15 + 2000*0.3 = 3000 + 3000 + 600 = 6600 micro-USD.
	charge, estimated, err := ResolveRunCharge(true, nil, usage, &price, 0)
	if err != nil || !estimated || charge != 6_600 {
		t.Fatalf("estimated charge = %d estimated=%v err=%v", charge, estimated, err)
	}

	// Known provider cost takes precedence over estimate.
	reported := int64(4_200)
	charge, estimated, err = ResolveRunCharge(true, &reported, usage, &price, 0)
	if err != nil || estimated || charge != 4_200 {
		t.Fatalf("reported charge = %d estimated=%v err=%v", charge, estimated, err)
	}

	// Unbudgeted run with unknown cost charges 0 without error.
	charge, estimated, err = ResolveRunCharge(false, nil, usage, nil, 0)
	if err != nil || estimated || charge != 0 {
		t.Fatalf("unbudgeted unknown = %d estimated=%v err=%v", charge, estimated, err)
	}

	// Budgeted run with no price table falls back to fallbackMicroUSD if set.
	charge, estimated, err = ResolveRunCharge(true, nil, usage, nil, 12_345)
	if err != nil || !estimated || charge != 12_345 {
		t.Fatalf("fallback = %d estimated=%v err=%v", charge, estimated, err)
	}

	// Budgeted run with no price and no fallback fails closed.
	if _, _, err := ResolveRunCharge(true, nil, usage, nil, 0); !errors.Is(err, ErrUnknownCost) {
		t.Fatalf("no price no fallback err = %v, want %v", err, ErrUnknownCost)
	}
}

func TestChargeActualPreservesFullSpendAndPausesOnCross(t *testing.T) {
	budget := int64(1_000_000) // $1.00
	spent, paused, err := ChargeActual(budget, 800_000, 100_000, false)
	if err != nil || spent != 900_000 || paused {
		t.Fatalf("under budget = spent:%d paused:%v err:%v", spent, paused, err)
	}

	// Final call crosses budget - spent (100_000 remaining, call costs 350_000).
	// Full actual spend (1_250_000) MUST be preserved and paused set to true.
	spent, paused, err = ChargeActual(budget, spent, 350_000, false)
	if err != nil || spent != 1_250_000 || !paused {
		t.Fatalf("crossed budget = spent:%d paused:%v err:%v", spent, paused, err)
	}

	// Subsequent call while paused is refused.
	spent2, paused2, err := ChargeActual(budget, spent, 1_000, paused)
	if !errors.Is(err, ErrExhausted) || spent2 != 1_250_000 || !paused2 {
		t.Fatalf("while paused = spent:%d paused:%v err:%v", spent2, paused2, err)
	}

	spent, paused, err = ChargeActual(0, 0, 0, false)
	if err != nil || spent != 0 || !paused {
		t.Fatalf("zero budget = spent:%d paused:%v err:%v", spent, paused, err)
	}
}

func TestRemainingBoundaryAndNegativeInput(t *testing.T) {
	for name, tc := range map[string]struct {
		budget, used, want int64
	}{
		"zero budget":                   {0, 0, 0},
		"negative budget":               {-5, 0, 0},
		"negative used":                 {100, -1, 100},
		"zero budget and negative used": {0, -1, 0},
		"used equals budget":            {100, 100, 0},
		"used is one under the budget":  {100, 99, 1},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Remaining(tc.budget, tc.used); got != tc.want {
				t.Fatalf("Remaining(%d, %d) = %d, want %d", tc.budget, tc.used, got, tc.want)
			}
		})
	}
}

func TestAvailableBoundaryAndNegativeInput(t *testing.T) {
	for name, tc := range map[string]struct {
		escrow Escrow
		want   int64
	}{
		"negative held":                 {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: -1}, 0},
		"negative spent":                {Escrow{BudgetMicroUSD: 10, SpentMicroUSD: -1}, 0},
		"held equals budget":            {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: 10}, 0},
		"held over budget":              {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: 11}, 0},
		"spent equals budget less held": {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: 3, SpentMicroUSD: 7}, 0},
		"spent over budget less held":   {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: 3, SpentMicroUSD: 8}, 0},
		"one micro-USD left":            {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: 3, SpentMicroUSD: 6}, 1},
		"nothing held":                  {Escrow{BudgetMicroUSD: 10, SpentMicroUSD: 4}, 6},
		"nothing spent":                 {Escrow{BudgetMicroUSD: 10, HeldMicroUSD: 4}, 6},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tc.escrow.Available(); got != tc.want {
				t.Fatalf("%+v.Available() = %d, want %d", tc.escrow, got, tc.want)
			}
		})
	}
}

func TestCheckRootBudgetSkipsUpperBoundWithoutMax(t *testing.T) {
	for name, maxBudget := range map[string]int64{"zero max": 0, "negative max": -1} {
		t.Run(name, func(t *testing.T) {
			if err := CheckRootBudget(DefaultMaxBudgetMicroUSD+1, maxBudget); err != nil {
				t.Fatalf("CheckRootBudget(default + 1, %d) = %v, want nil", maxBudget, err)
			}
			for _, bad := range []int64{0, -1} {
				if err := CheckRootBudget(bad, maxBudget); !errors.Is(err, ErrBudget) {
					t.Fatalf("CheckRootBudget(%d, %d) = %v, want %v", bad, maxBudget, err, ErrBudget)
				}
			}
		})
	}
}

func TestBudgetFitsBoundaryAndNegativeInput(t *testing.T) {
	for name, tc := range map[string]struct {
		budget, held, amount, maxAmount int64
		wantErr                         error
	}{
		"zero amount":             {10, 0, 0, 0, ErrBudget},
		"negative amount":         {10, 0, -1, 0, ErrBudget},
		"one micro-USD":           {10, 0, 1, 1, nil},
		"no cap":                  {10, 0, 10, 0, nil},
		"negative cap":            {10, 0, 10, -1, nil},
		"amount equals cap":       {10, 0, 5, 5, nil},
		"amount is cap plus one":  {10, 0, 6, 5, ErrBudget},
		"negative held":           {10, -1, 5, 0, ErrBudget},
		"held equals budget":      {10, 10, 1, 0, ErrBudget},
		"held over budget":        {10, 11, 1, 0, ErrBudget},
		"amount equals room":      {10, 3, 7, 0, nil},
		"amount is room plus one": {10, 3, 8, 0, ErrBudget},
	} {
		t.Run(name, func(t *testing.T) {
			err := BudgetFits(tc.budget, tc.held, tc.amount, tc.maxAmount)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("BudgetFits(%d, %d, %d, %d) = %v, want %v", tc.budget, tc.held, tc.amount, tc.maxAmount, err, tc.wantErr)
			}
		})
	}
}

func TestAllocateChildRefusesBrokenParentAndAccumulatesHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		parent  Escrow
		wantErr error
	}{
		"paused":              {Escrow{BudgetMicroUSD: 100, Paused: true}, ErrExhausted},
		"negative spent":      {Escrow{BudgetMicroUSD: 100, SpentMicroUSD: -1}, ErrEscrow},
		"negative held":       {Escrow{BudgetMicroUSD: 100, HeldMicroUSD: -1}, ErrEscrow},
		"spent over budget":   {Escrow{BudgetMicroUSD: 100, SpentMicroUSD: 101}, ErrEscrow},
		"spent equals budget": {Escrow{BudgetMicroUSD: 100, SpentMicroUSD: 100}, ErrBudget},
	} {
		t.Run(name, func(t *testing.T) {
			nextParent, child, err := AllocateChild(tc.parent, 1, 0)
			if !errors.Is(err, tc.wantErr) || nextParent != tc.parent || child != (Escrow{}) {
				t.Fatalf("AllocateChild(%+v, 1, 0) = %+v, %+v, %v; want the parent back, an empty child and %v", tc.parent, nextParent, child, err, tc.wantErr)
			}
		})
	}
	nextParent, child, err := AllocateChild(Escrow{BudgetMicroUSD: 100}, 10, 0)
	wantParent := Escrow{BudgetMicroUSD: 100, HeldMicroUSD: 10}
	if err != nil || nextParent != wantParent || child.BudgetMicroUSD != 10 {
		t.Fatalf("first allocation = %+v, %+v, %v; want %+v and a child budget of 10", nextParent, child, err, wantParent)
	}
	// A parent that already holds funds adds the new hold to them.
	nextParent, child, err = AllocateChild(Escrow{BudgetMicroUSD: 100, HeldMicroUSD: 30, SpentMicroUSD: 20}, 10, 0)
	wantParent = Escrow{BudgetMicroUSD: 100, HeldMicroUSD: 40, SpentMicroUSD: 20}
	if err != nil || nextParent != wantParent || child.BudgetMicroUSD != 10 {
		t.Fatalf("second allocation = %+v, %+v, %v; want %+v and a child budget of 10", nextParent, child, err, wantParent)
	}
}

func TestReleaseChildZeroPartialAndExact(t *testing.T) {
	for name, tc := range map[string]struct {
		held, childBudget, wantHeld int64
		wantErr                     error
	}{
		"negative child budget": {5, -1, 5, ErrEscrow},
		"zero child budget":     {5, 0, 5, nil},
		"partial release":       {5, 2, 3, nil},
		"exact full release":    {5, 5, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			parent := Escrow{BudgetMicroUSD: 9, HeldMicroUSD: tc.held, SpentMicroUSD: 4}
			want := parent
			want.HeldMicroUSD = tc.wantHeld
			got, err := ReleaseChild(parent, tc.childBudget)
			if !errors.Is(err, tc.wantErr) || got != want {
				t.Fatalf("ReleaseChild(%+v, %d) = %+v, %v; want %+v, %v", parent, tc.childBudget, got, err, want, tc.wantErr)
			}
		})
	}
}

// flatPrice returns a price with the same rate on every dimension.
func flatPrice(rate int64) TokenPrice {
	return TokenPrice{
		InputMicroUSDPerMTok:      int64Ptr(rate),
		OutputMicroUSDPerMTok:     int64Ptr(rate),
		CacheReadMicroUSDPerMTok:  int64Ptr(rate),
		CacheWriteMicroUSDPerMTok: int64Ptr(rate),
		ReasoningMicroUSDPerMTok:  int64Ptr(rate),
	}
}

func TestEstimateMicroUSDRefusesNegativeTokensOnEveryDimension(t *testing.T) {
	for name, usage := range map[string]TokenUsage{
		"input":       {InputTokens: -1},
		"output":      {OutputTokens: -1},
		"cache read":  {CacheReadTokens: -1},
		"cache write": {CacheWriteTokens: -1},
		"reasoning":   {ReasoningTokens: -1},
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := EstimateMicroUSD(usage, flatPrice(1)); got != 0 || ok {
				t.Fatalf("EstimateMicroUSD(%+v, rate 1) = %d, %v; want 0, false", usage, got, ok)
			}
		})
	}
}

func TestEstimateMicroUSDRatesCeilingAndOverflow(t *testing.T) {
	// The largest token counts whose cost still fits int64, at rate 1 and at rate 3.
	const maxTokens = 9_223_372_036_853_775_808
	const maxTokensRate3 = 3_074_457_345_617_925_269
	// The most a single dimension adds, so all five together stay far below int64.
	const maxDim = 9_223_372_036_854
	for name, tc := range map[string]struct {
		usage TokenUsage
		price TokenPrice
		want  int64
		ok    bool
	}{
		"no tokens and no rates":                      {TokenUsage{}, TokenPrice{}, 0, true},
		"input without a rate":                        {TokenUsage{InputTokens: 1}, TokenPrice{}, 0, false},
		"output without a rate":                       {TokenUsage{OutputTokens: 1}, TokenPrice{}, 0, false},
		"cache read without a rate":                   {TokenUsage{CacheReadTokens: 1}, TokenPrice{}, 0, false},
		"cache write without a rate":                  {TokenUsage{CacheWriteTokens: 1}, TokenPrice{}, 0, false},
		"negative rate":                               {TokenUsage{InputTokens: 1}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(-1)}, 0, false},
		"zero rate":                                   {TokenUsage{InputTokens: 1}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(0)}, 0, true},
		"one token rounds up":                         {TokenUsage{InputTokens: 1}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(1)}, 1, true},
		"one million tokens at rate one":              {TokenUsage{InputTokens: 1_000_000}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(1)}, 1, true},
		"one million and one tokens at rate one":      {TokenUsage{InputTokens: 1_000_001}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(1)}, 2, true},
		"cache write priced":                          {TokenUsage{InputTokens: 1_000_000, CacheWriteTokens: 2_000_000}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(1), CacheWriteMicroUSDPerMTok: int64Ptr(3)}, 7, true},
		"reasoning at its own rate":                   {TokenUsage{ReasoningTokens: 1_000_000}, TokenPrice{OutputMicroUSDPerMTok: int64Ptr(1), ReasoningMicroUSDPerMTok: int64Ptr(2)}, 2, true},
		"reasoning falls back to the output rate":     {TokenUsage{ReasoningTokens: 1_000_000}, TokenPrice{OutputMicroUSDPerMTok: int64Ptr(1)}, 1, true},
		"reasoning without reasoning and output rate": {TokenUsage{ReasoningTokens: 1_000_000}, TokenPrice{}, 0, false},
		"input at the overflow boundary":              {TokenUsage{InputTokens: maxTokens}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(1)}, maxDim, true},
		"input one token over the boundary":           {TokenUsage{InputTokens: maxTokens + 1}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(1)}, 0, false},
		"rate three at the overflow boundary":         {TokenUsage{InputTokens: maxTokensRate3}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(3)}, maxDim, true},
		"rate three one token over the boundary":      {TokenUsage{InputTokens: maxTokensRate3 + 1}, TokenPrice{InputMicroUSDPerMTok: int64Ptr(3)}, 0, false},
		"every dimension at the overflow boundary": {
			TokenUsage{InputTokens: maxTokens, OutputTokens: maxTokens, CacheReadTokens: maxTokens, CacheWriteTokens: maxTokens, ReasoningTokens: maxTokens},
			flatPrice(1), 5 * maxDim, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := EstimateMicroUSD(tc.usage, tc.price)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("EstimateMicroUSD(%+v, %+v) = %d, %v; want %d, %v", tc.usage, tc.price, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestResolveRunChargeReportedCostAndFallbackBoundaries(t *testing.T) {
	for name, tc := range map[string]struct {
		reported int64
		wantErr  error
	}{
		"negative reported cost": {-1, ErrBudget},
		"zero reported cost":     {0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			charge, estimated, err := ResolveRunCharge(true, &tc.reported, TokenUsage{}, nil, 100)
			if !errors.Is(err, tc.wantErr) || charge != 0 || estimated {
				t.Fatalf("reported %d = %d estimated=%v err=%v; want 0, false, %v", tc.reported, charge, estimated, err, tc.wantErr)
			}
		})
	}
	// The output tokens have no rate, so this price cannot price the usage.
	usage := TokenUsage{InputTokens: 1, OutputTokens: 1}
	incomplete := TokenPrice{InputMicroUSDPerMTok: int64Ptr(1)}
	for name, tc := range map[string]struct {
		price    *TokenPrice
		fallback int64
		want     int64
		wantErr  error
	}{
		"incomplete price falls back":             {&incomplete, 12_345, 12_345, nil},
		"incomplete price without fallback":       {&incomplete, 0, 0, ErrUnknownCost},
		"incomplete price with negative fallback": {&incomplete, -1, 0, ErrUnknownCost},
		"no price with negative fallback":         {nil, -1, 0, ErrUnknownCost},
	} {
		t.Run(name, func(t *testing.T) {
			charge, estimated, err := ResolveRunCharge(true, nil, usage, tc.price, tc.fallback)
			if !errors.Is(err, tc.wantErr) || charge != tc.want || estimated != (tc.wantErr == nil) {
				t.Fatalf("fallback %d = %d estimated=%v err=%v; want %d, %v, %v", tc.fallback, charge, estimated, err, tc.want, tc.wantErr == nil, tc.wantErr)
			}
		})
	}
}

func TestChargeActualNegativeInputAndOverflow(t *testing.T) {
	for name, tc := range map[string]struct {
		budget, spent, amount int64
		paused                bool
		wantSpent             int64
		wantPaused            bool
		wantErr               error
	}{
		"negative amount":                {10, 0, -1, false, 0, false, ErrBudget},
		"negative budget":                {-1, 0, 1, false, 0, false, ErrBudget},
		"negative spent":                 {10, -1, 1, false, -1, false, ErrBudget},
		"zero amount at the budget":      {10, 10, 0, false, 10, true, nil},
		"amount reaches the budget":      {10, 7, 3, false, 10, true, nil},
		"amount is one under the budget": {10, 7, 2, false, 9, false, nil},
		"amount fills int64 exactly":     {math.MaxInt64, 5, math.MaxInt64 - 5, false, math.MaxInt64, true, nil},
		"amount overflows int64":         {math.MaxInt64, 5, math.MaxInt64 - 4, false, 5, true, ErrBudget},
	} {
		t.Run(name, func(t *testing.T) {
			spent, paused, err := ChargeActual(tc.budget, tc.spent, tc.amount, tc.paused)
			if !errors.Is(err, tc.wantErr) || spent != tc.wantSpent || paused != tc.wantPaused {
				t.Fatalf("ChargeActual(%d, %d, %d, %v) = %d, %v, %v; want %d, %v, %v", tc.budget, tc.spent, tc.amount, tc.paused, spent, paused, err, tc.wantSpent, tc.wantPaused, tc.wantErr)
			}
		})
	}
}

package domain

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// EmbedDim is the only vector length the embed route returns. Facts store
// halfvec(1024), with shorter vectors padded with zeros.
const EmbedDim = 1024

// MaxEmbedInputs is the most texts one embed call accepts.
const MaxEmbedInputs = 64

// WorkspaceEmbedRoute is the ledger route of an embed call that names no
// route: it uses the workspace embedding model. A route name holds no colon,
// so it never mixes with a real route.
const WorkspaceEmbedRoute = "workspace:embedding"

// TestEmbeddingRoute is the ledger route of the fixed candidate-model test.
const TestEmbeddingRoute = "embedding:test"

// TestEmbeddingText is the only text sent while checking a candidate model.
const TestEmbeddingText = "Upmo embedding test"

// Refusals of an embed call that names no route.
var (
	// ErrNoEmbeddingModel is a workspace that names no embedding model.
	ErrNoEmbeddingModel error = Invalid("No embedding model is set.")
	// ErrEmbeddingAccount is a setting whose account is deleted, disabled,
	// not shared with everyone, or has retired the model.
	ErrEmbeddingAccount error = Invalid("The workspace embedding model cannot be used.")
	// ErrEmbedCredential is a credential ref on such a call.
	ErrEmbedCredential error = Invalid("An embed call without a route takes no credential.")
	// ErrNoReindex is an embed reindex call with no running state.
	ErrNoReindex error = Invalid("No reindex is running.")
	// ErrReindexEmbeddingAccount is a running reindex whose account is no longer usable.
	ErrReindexEmbeddingAccount = errors.New("gateway: the reindex embedding account cannot be used")
	// ErrReindexEmbedBody is a reindex call that names a caller-controlled route or payer.
	ErrReindexEmbedBody error = Invalid("A reindex embed call takes no route, credential or person.")
	// ErrTestEmbedBody is a test embed call with caller-controlled routing or text.
	ErrTestEmbedBody error = Invalid("A test embed call names one account and one person.")
	// ErrTestEmbedding is a test response that cannot become an Upmo vector.
	ErrTestEmbedding error = Invalid("The test embedding is not usable.")
	// ErrEmbedVector marks a provider response whose vectors are unusable.
	ErrEmbedVector = errors.New("gateway: invalid embedding vector")
)

// CheckEmbedInputs rejects an empty batch, a blank text, or a batch over the cap.
func CheckEmbedInputs(inputs []string) error {
	if len(inputs) == 0 {
		return fmt.Errorf("gateway: embed input is empty")
	}
	if len(inputs) > MaxEmbedInputs {
		return fmt.Errorf("gateway: embed input exceeds %d", MaxEmbedInputs)
	}
	for _, text := range inputs {
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("gateway: embed input is empty")
		}
	}
	return nil
}

// EmbedTooWide records the provider's actual vector size.
type EmbedTooWide int

func (e EmbedTooWide) Error() string {
	return fmt.Sprintf("%s: dimension %d, want %d", ErrEmbedVector, e, EmbedDim)
}

func (e EmbedTooWide) Unwrap() error { return ErrEmbedVector }

// CheckEmbeddings requires one finite, non-zero vector of EmbedDim per input.
func CheckEmbeddings(n int, vectors [][]float32) error {
	if len(vectors) != n {
		return fmt.Errorf("%w: count %d, want %d", ErrEmbedVector, len(vectors), n)
	}
	for _, v := range vectors {
		if len(v) > EmbedDim {
			return EmbedTooWide(len(v))
		}
		if len(v) != EmbedDim {
			return fmt.Errorf("%w: dimension %d, want %d", ErrEmbedVector, len(v), EmbedDim)
		}
		var norm float64
		for _, x := range v {
			f := float64(x)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return fmt.Errorf("%w: values must be finite", ErrEmbedVector)
			}
			norm += f * f
		}
		if norm == 0 {
			return fmt.Errorf("%w: vector has zero norm", ErrEmbedVector)
		}
	}
	return nil
}

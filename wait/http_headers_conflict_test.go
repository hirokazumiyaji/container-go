package wait

import (
	"context"
	"errors"
	"testing"
)

func TestWithHeadersRejectsCaseInsensitiveDuplicates(t *testing.T) {
	t.Parallel()
	for i := 0; i < 100; i++ {
		strategy := ForHTTP("/").WithHeaders(map[string]string{
			"X-Probe": "first",
			"x-probe": "second",
		})
		err := Validate(strategy)
		if err == nil {
			t.Fatal("Validate accepted two spellings of the same header")
		}
		var configErr *ConfigError
		if !errors.As(err, &configErr) {
			t.Fatalf("Validate error = %T %v, want *ConfigError", err, err)
		}
		if configErr.Strategy != "ForHTTP" || configErr.Field != "header" || configErr.Value != "X-Probe" {
			t.Fatalf("ConfigError = %+v, want ForHTTP header X-Probe", configErr)
		}
		if !errors.Is(err, ErrInvalidConfiguration) {
			t.Fatalf("Validate error = %v, want ErrInvalidConfiguration", err)
		}
		waitErr := strategy.WaitUntilReady(context.Background(), newFakeTarget())
		if !errors.As(waitErr, &configErr) || configErr.Strategy != "ForHTTP" || configErr.Field != "header" {
			t.Fatalf("WaitUntilReady error = %v, want ForHTTP header ConfigError", waitErr)
		}
	}
}

func TestWithHeadersAllowsDeterministicOverridesAcrossCalls(t *testing.T) {
	t.Parallel()
	strategy := ForHTTP("/").
		WithHeader("x-probe", "first").
		WithHeaders(map[string]string{"X-Probe": "second", "X-Other": "value"})
	if err := Validate(strategy); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := strategy.headers["X-Probe"]; got != "second" {
		t.Fatalf("X-Probe = %q, want the later WithHeaders value", got)
	}
	if got := strategy.headers["X-Other"]; got != "value" {
		t.Fatalf("X-Other = %q, want value", got)
	}
	// Successive single-header calls keep deterministic last-call-wins
	// behavior rather than being treated as one ambiguous map.
	successive := ForHTTP("/").WithHeader("x-probe", "first").WithHeader("X-Probe", "second")
	if err := Validate(successive); err != nil {
		t.Fatalf("Validate successive WithHeader: %v", err)
	}
	if got := successive.headers["X-Probe"]; got != "second" {
		t.Fatalf("successive X-Probe = %q, want second", got)
	}
}

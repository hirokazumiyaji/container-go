package container

import "testing"

func TestWithLabelsValidationErrorIsDeterministic(t *testing.T) {
	t.Parallel()
	const want = `invalid label key "Also Bad"`
	for i := 0; i < 200; i++ {
		cfg := newConfig()
		err := WithLabels(map[string]string{"Bad Key": "1", "Also Bad": "2"})(cfg)
		if err == nil {
			t.Fatal("WithLabels accepted invalid keys")
		}
		if got := err.Error(); got != want {
			t.Fatalf("iteration %d: error = %q, want %q", i, got, want)
		}
	}
}

func TestWithLabelsCopiesSortedEntries(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	labels := map[string]string{"z.example/last": "3", "a.example/first": "1", "m.example/mid": "2"}
	if err := WithLabels(labels)(cfg); err != nil {
		t.Fatalf("WithLabels: %v", err)
	}
	for key, value := range labels {
		if got := cfg.labels[key]; got != value {
			t.Errorf("cfg.labels[%q] = %q, want %q", key, got, value)
		}
	}
}

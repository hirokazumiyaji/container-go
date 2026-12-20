package wait

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestValidateRejectsNilMatcherOptions(t *testing.T) {
	t.Parallel()
	dsn := func(string, int) string { return "dsn" }
	tests := []struct {
		name      string
		strategy  Strategy
		wantName  string
		wantField string
	}{
		{
			name:      "ForExec exit code matcher",
			strategy:  ForExec([]string{"true"}).WithExitCodeMatcher(nil),
			wantName:  "ForExec",
			wantField: "exit code matcher",
		},
		{
			name:      "ForExec response matcher",
			strategy:  ForExec([]string{"true"}).WithResponseMatcher(nil),
			wantName:  "ForExec",
			wantField: "response matcher",
		},
		{
			name:      "ForHTTP status code matcher",
			strategy:  ForHTTP("/").WithStatusCodeMatcher(nil),
			wantName:  "ForHTTP",
			wantField: "status code matcher",
		},
		{
			name:      "ForHTTP response matcher",
			strategy:  ForHTTP("/").WithResponseMatcher(nil),
			wantName:  "ForHTTP",
			wantField: "response matcher",
		},
		{
			name:      "ForSQL query matcher with query",
			strategy:  ForSQL("5432/tcp", fakeSQLDriverName, dsn).WithQuery("SELECT 1").WithQueryMatcher(nil),
			wantName:  "ForSQL",
			wantField: "query matcher",
		},
		{
			name:      "ForSQL query matcher without query",
			strategy:  ForSQL("5432/tcp", fakeSQLDriverName, dsn).WithQueryMatcher(nil),
			wantName:  "ForSQL",
			wantField: "query matcher",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(tc.strategy)
			if err == nil {
				t.Fatal("Validate accepted a nil matcher")
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("Validate error = %T %v, want *ConfigError", err, err)
			}
			if configErr.Strategy != tc.wantName || configErr.Field != tc.wantField {
				t.Fatalf("ConfigError = %+v, want strategy %q field %q", configErr, tc.wantName, tc.wantField)
			}
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("Validate error = %v, want ErrInvalidConfiguration", err)
			}
			waitErr := tc.strategy.WaitUntilReady(context.Background(), newFakeTarget())
			if !errors.As(waitErr, &configErr) || configErr.Strategy != tc.wantName || configErr.Field != tc.wantField {
				t.Fatalf("WaitUntilReady error = %v, want %s %s ConfigError", waitErr, tc.wantName, tc.wantField)
			}
		})
	}
}

func TestValidateAcceptsMatcherReplacedByAnotherOption(t *testing.T) {
	t.Parallel()
	if err := Validate(ForHTTP("/").WithStatusCodeMatcher(nil).WithStatusCode(204)); err != nil {
		t.Fatalf("WithStatusCode did not replace nil status matcher: %v", err)
	}
	if err := Validate(ForExec([]string{"true"}).WithResponseMatcher(nil).WithOutputContains("ok")); err != nil {
		t.Fatalf("WithOutputContains did not replace nil response matcher: %v", err)
	}
	if err := Validate(ForExec([]string{"true"}).WithExitCodeMatcher(func(int) bool { return true })); err != nil {
		t.Fatalf("non-nil exit matcher rejected: %v", err)
	}
	rowsMatcher := func(*sql.Rows) (bool, error) { return true, nil }
	if err := Validate(ForSQL("5432/tcp", fakeSQLDriverName, func(string, int) string { return "dsn" }).WithQuery("SELECT 1").WithQueryMatcher(rowsMatcher)); err != nil {
		t.Fatalf("non-nil query matcher rejected: %v", err)
	}
}

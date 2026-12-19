package carbon

import (
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

func TestCarbonTransformRejectsConcurrentCostUpdate(t *testing.T) {
	p := New()
	p.SetBudget("org", 1)
	in := verticals.Request{OrgID: "org", ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000)}
	_, remap, err := p.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, "claude-haiku", remap.Model)
	require.Equal(t, "true", remap.Metadata["carbon_remapped"])
	in.Metadata = map[string]string{"keep": "yes", "original_model": "caller"}

	synctest.Test(t, func(t *testing.T) {
		staged, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		afterHostActions(t, p.program, func() {
			close(staged)
			<-resume
		})
		var out verticals.Response
		var transformErr error
		go func() {
			defer close(done)
			_, out, transformErr = p.Transform(t.Context(), in)
		}()
		synctest.Wait()
		select {
		case <-staged:
		default:
			t.Fatal("transform did not reach the post-substitution barrier")
		}
		copy := *p
		budgetErr := copy.SetBudgetChecked("org", 100)
		factorErr := copy.SetFactorChecked("gpt-4o", "updater", 20)
		close(resume)
		<-done

		require.NoError(t, budgetErr)
		require.NoError(t, factorErr)
		require.ErrorIs(t, transformErr, profile.ErrConcurrent)
		require.Equal(t, verticals.Response{Deny: true}, out)
		require.Equal(t, map[string]string{"keep": "yes", "original_model": "caller"}, in.Metadata)
		require.Equal(t, Budget{LimitGrams: 100}, p.GetBudget("org"))
		require.Equal(t, EmissionFactor{Model: "gpt-4o", Provider: "updater", GramsPer1M: 20}, p.GetFactor("gpt-4o"))
	})
}

func afterHostActions(t *testing.T, p *profile.Program, wait func()) {
	t.Helper()
	// The host has no pre-commit hook. Append a barrier without replacing the compiled actions.
	pipeline := reflect.ValueOf(p).Elem().FieldByName("pipeline")
	require.Equal(t, reflect.Struct, pipeline.Kind(), "host pipeline layout changed")
	field := pipeline.FieldByName("actions")
	require.True(t, field.IsValid() && field.CanAddr(), "host action layout changed")
	actions := reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Elem()
	require.NotEmpty(t, actions.Interface(), "expected compiled carbon substitution")
	barrier := reflect.MakeFunc(actions.Type().Elem(), func([]reflect.Value) []reflect.Value {
		wait()
		return []reflect.Value{reflect.Zero(reflect.TypeFor[error]())}
	})
	actions.Set(reflect.Append(actions, barrier))
}

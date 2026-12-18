package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReportCoordinatorPrioritizesLiveWorkBetweenImportBatches(t *testing.T) {
	coordinator := newReportCoordinator()
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var order []string
	record := func(name string) ([]byte, error) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
		if name == "import-1" {
			close(started)
			<-release
		}
		return []byte(name), nil
	}
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return record(args[0])
	}
	finished := make(chan error, 3)
	go func() {
		_, err := coordinator.runProcess(context.Background(), reportPriorityImport, 5*time.Minute, runner, "reader", "import-1")
		if err == nil {
			_, err = coordinator.runProcess(context.Background(), reportPriorityImport, 5*time.Minute, runner, "reader", "import-2")
		}
		finished <- err
	}()
	<-started
	go func() {
		_, err := coordinator.runProcess(context.Background(), reportPriorityCollector, reportTimeout, runner, "reader", "collector")
		finished <- err
	}()
	go func() {
		_, err := coordinator.runProcess(context.Background(), reportPriorityInteractive, reportTimeout, runner, "reader", "interactive")
		finished <- err
	}()
	require.Eventually(t, func() bool {
		coordinator.mu.Lock()
		defer coordinator.mu.Unlock()
		return len(coordinator.queued) == 2
	}, time.Second, time.Millisecond)
	close(release)
	for range 3 {
		require.NoError(t, <-finished)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"import-1", "interactive", "collector", "import-2"}, order)
}

func TestReportCoordinatorAppliesIndependentInteractiveAndImportBudgets(t *testing.T) {
	coordinator := newReportCoordinator()
	var interactive time.Duration
	var imported time.Duration
	measure := func(target *time.Duration) runner {
		return func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			*target = time.Until(deadline)
			return []byte(`{"entries":[]}`), nil
		}
	}
	_, err := coordinator.runScoped(context.Background(), resolvedCommand{Argv: []string{"fixture"}}, "interactive", measure(&interactive))
	require.NoError(t, err)
	_, err = coordinator.runProcess(context.Background(), reportPriorityImport, importSourceReadBudget, measure(&imported), "reader", "batch")
	require.NoError(t, err)
	require.InDelta(t, reportTimeout, interactive, float64(time.Second))
	require.InDelta(t, importSourceReadBudget, imported, float64(time.Second))
	require.Greater(t, imported, interactive)
}

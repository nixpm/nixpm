package cli

import (
	"fmt"
	"runtime"
	"sync"

	"nixpm.dev/nixpm/internal/manifest"
)

// runAppsConcurrently executes fn across apps using up to `jobs` worker goroutines.
// When jobs <= 0 it defaults to min(runtime.NumCPU(), len(apps)).
func runAppsConcurrently(apps []*manifest.AppConfig, jobs int, fn func(app *manifest.AppConfig) error) error {
	if len(apps) <= 1 || jobs == 1 {
		for _, app := range apps {
			if err := fn(app); err != nil {
				return err
			}
		}
		return nil
	}
	if jobs <= 0 {
		jobs = runtime.NumCPU()
	}
	if jobs > len(apps) {
		jobs = len(apps)
	}

	sem := make(chan struct{}, jobs)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []error

	for _, app := range apps {
		wg.Add(1)
		sem <- struct{}{}
		go func(a *manifest.AppConfig) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(a); err != nil {
				errMu.Lock()
				errs = append(errs, fmt.Errorf("[%s] %w", a.Name, err))
				errMu.Unlock()
			}
		}(app)
	}
	wg.Wait()

	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

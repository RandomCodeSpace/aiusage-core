package collect

import (
	"context"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
)

const minInterval = time.Second

// Run collects immediately, then on ticks or triggers. Use one collector per database.
func Run(ctx context.Context, interval time.Duration, reg *adapter.Registry, st Store, dc adapter.DiscoverConfig, opts ...Option) error {
	interval = max(interval, minInterval)
	o := options(opts)
	gap := max(o.minInterval, minInterval)
	trigger := o.trigger

	drainTrigger := func() {
		for queued := len(trigger); queued > 0; queued-- {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-trigger:
				if !ok {
					trigger = nil
				}
			default:
				return
			}
		}
	}

	var lastStart time.Time
	pass := func() {
		lastStart = time.Now()
		stats, err := RunOnce(ctx, reg, st, dc, opts...)
		if o.onCycle != nil {
			o.onCycle(stats, err)
		}
	}

	drainTrigger()
	pass()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-trigger:
			if !ok {
				trigger = nil
				continue
			}
		case <-ticker.C:
		}

		if delay := time.Until(lastStart.Add(gap)); delay > 0 {
			timer := time.NewTimer(delay)
		waiting:
			for {
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil
				case _, ok := <-trigger:
					if !ok {
						trigger = nil
					}
				case <-ticker.C:
				case <-timer.C:
					break waiting
				}
			}
		}

		drainTrigger()
		select {
		case <-ticker.C:
		default:
		}
		if ctx.Err() != nil {
			return nil
		}
		pass()
	}
}

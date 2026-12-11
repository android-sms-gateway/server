package worker

import "go.uber.org/fx"

// Module exposes the worker's fx graph so graph tests can validate that every
// constructor in it can be satisfied.
func Module() fx.Option {
	return module()
}

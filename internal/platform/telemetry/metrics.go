package telemetry

import "github.com/prometheus/client_golang/prometheus"

// RegisterCounterVec registers c with Prometheus and returns it, or returns
// the counter already registered under its name. It panics when c cannot be
// registered for any other reason.
func RegisterCounterVec(c *prometheus.CounterVec) *prometheus.CounterVec {
	if err := prometheus.DefaultRegisterer.Register(c); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			return are.ExistingCollector.(*prometheus.CounterVec)
		}
		panic(err)
	}
	return c
}

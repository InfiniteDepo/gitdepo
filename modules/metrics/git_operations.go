// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package metrics

import (
	"forgejo.org/modules/git"

	"github.com/prometheus/client_golang/prometheus"
)

// GitOperationsCollector exposes the clone, fetch and push operations holding a [git] MAX_CONCURRENT_OPERATIONS slot,
// and those refused because no slot became free in time.
type GitOperationsCollector struct {
	inFlight, refused *prometheus.Desc
}

func NewGitOperationsCollector() *GitOperationsCollector {
	return &GitOperationsCollector{
		inFlight: prometheus.NewDesc(namespace+"git_operations_in_flight", "Git clone, fetch and push operations running now (counted while MAX_CONCURRENT_OPERATIONS is on)", nil, nil),
		refused:  prometheus.NewDesc(namespace+"git_operations_refused_total", "Git operations refused because the server was busy", nil, nil),
	}
}

func (c *GitOperationsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.inFlight
	ch <- c.refused
}

func (c *GitOperationsCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(c.inFlight, prometheus.GaugeValue, float64(git.OperationsInFlight.Load()))
	ch <- prometheus.MustNewConstMetric(c.refused, prometheus.CounterValue, float64(git.OperationsRefused.Load()))
}

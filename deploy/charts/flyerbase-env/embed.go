// Package chart holds the flyerbase-env Helm chart, so the CLI can install a
// project env without a checkout.
package chart

import "embed"

// FS is the chart's directory.
//
//go:embed Chart.yaml values.yaml values-minimal.yaml edge all:templates
var FS embed.FS

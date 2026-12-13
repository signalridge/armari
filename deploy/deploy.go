// Package deploy embeds the deployment files the app itself needs at run
// time, so the desktop "start parse services" action and the documented
// `docker compose -f deploy/compose.yaml up -d` use the same single file
// (spec.md §8.5).
package deploy

import _ "embed"

// ComposeYAML is deploy/compose.yaml: GROBID and docling-serve with pinned
// images, bound to 127.0.0.1.
//
//go:embed compose.yaml
var ComposeYAML []byte

// Package pipeline holds armari's background processing pipeline (spec.md §8):
// the River job-kind argument types (identify, scrape, fetch_pdf, parse.*, chunk,
// embed, extract, maintenance, sync, import) and the conversion from raw job
// requests to typed arguments.
//
// platform/sched stays kind-agnostic: it only knows River, fencing and queues.
package pipeline

import ()

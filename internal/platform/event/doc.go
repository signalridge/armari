// Package event implements a bounded, drop-on-overflow in-process broadcast bus
// with monotonic sequence numbers, epoch detection, and coalescing by
// paper/job/config generation (M-A-13).
package event

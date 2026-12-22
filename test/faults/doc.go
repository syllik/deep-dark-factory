// Package faults wraps the forge, the pusher and the daemon's store so that
// a test can make exactly one of their writes fail, lose its answer or stop
// the daemon (M3 plan Task 43).
//
// An Injector holds one Fault, which fires once at the Nth matching write.
// After that, and for every read, the wrappers only delegate, so a restarted
// engine can use the same wrapped ports. The wrappers embed no interface: a
// new port method fails the build until it is classified here as a read or
// a write.
//
// An Injector is safe for concurrent use. Nothing outside test/** may import
// this package (test/boundaries rule test-tree).
package faults

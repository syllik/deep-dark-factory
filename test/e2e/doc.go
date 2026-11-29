// Package e2e holds the end-to-end tests of the engine: each test opens the
// daemon through daemon.Open from YAML config bytes, on forge-local over a
// bare repository, sandbox-fake, the scripted fake agent, a fake clock and
// instance lock and a file-backed SQLite store, ticks it, and observes the
// result only from outside the engine: git reads of the bare remote, a
// second handle on the store file, forge-local's record files and
// forge-local reopened on the same data directory, the fake agent's
// recorded calls and the captured daemon logs.
//
// The tests cover intake to merge, propose, decomposition into children,
// review fixing and CI flakes. Nothing here uses the network, Docker or a
// real agent CLI.
package e2e

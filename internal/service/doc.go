// Package service keeps the programs of a crew running that carry its board to
// weside: the crew's collector, a command somebody registered, and a carrier
// (`weside crew serve`) for each document the collector writes. It knows nothing
// of the collector but its exit code, and reads only the documents and the
// carriers' files in <state dir>/crew.
//
// # What it starts
//
// Nothing without a registration (service.json), which only `install` writes, at
// the person's word. The collector runs once per crew. A carrier starts for a
// document written since the collector was started, so that nothing an earlier
// one wrote goes out, and ends when its document has not been written for five
// minutes. A collector that ends with ExitUnusable, or that is not there, ends
// the crew's carriers. After exit 0 a child starts again at once, ten
// seconds after its last start at the earliest, else after 10 to 240 seconds.
//
// # What it hands on
//
// A child gets HOME, PATH, LANG and the variables of KeptNames that were named at
// install, no other one, and so no token: a carrier reads the login from the
// CLI's own store and sends only for the account that was signed in at install.
//
// # How it ends
//
// Each child leads a process group of its own. Ending one means TERM to the
// group, KILL after ten seconds, and waiting until the group is gone. A program
// that moved into a session of its own is not part of it and goes on. When
// the service itself is killed, Linux ends its carriers at once; what else is left
// is ended by the next service, by pid and start time.
// When the installed CLI changes, the service ends its children and replaces
// itself with the new one, in the same process.
package service

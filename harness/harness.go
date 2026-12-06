// Package harness holds tools and wrappers over the harness's own
// capabilities: what a tool finds on its context
// ([agenttool.OutputsFrom], [agenttool.ElicitorFrom]) rather than what
// it is built with. A workspace tool acts in the workspace it was given
// (files, processes); a harness tool acts on the agent's own machinery,
// runs where the harness runs, and works under any harness that puts
// the capability on the context.
//
// Like the agenttool contract it imports openresponses and the standard
// library only.
package harness

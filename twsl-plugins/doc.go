// Package twslplugins is the home of the twsl edition's pure plugins.
//
// A plugin belongs in this module only when it can run on an unmodified
// Bifrost: it depends on core/schemas (and framework interfaces), implements
// one of the plugin hook interfaces, and needs no transport edit, no route and
// no OSS seam of its own. Anything that needs the edition server, a private
// route, a table, a migration or an auth chain belongs in the sibling `twsl`
// module instead.
//
// No OSS module imports this module. The edition composition root in
// `twsl/cmd/bifrost-http` imports it and registers its factories.
package twslplugins

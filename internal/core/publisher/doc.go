// Package publisher holds the trusted Publisher's code (spec §5.2 Publisher,
// docs/concepts/roles.md#publisher). This part is pure text: Sanitize makes
// agent-written text safe for the change's sanitized section and Redactor
// removes secrets by loaded value and by pattern (spec §8.4). Agent text needs
// both: Redactor.Settle, SettleLine, Clean and CleanLine accept it only when
// three orders agree (sanitize first, redact first, and remove only control and
// hidden characters first), and withhold it otherwise; the comment of settle
// states what this does not cover. Calling Sanitize and Redact one after the
// other is not enough. RenderBody and SquashMessage write the change body and
// squash message from the project's change template
// (docs/concepts/lifecycle.md#publishing). No function here does I/O, reads a
// clock or the environment, or logs.
package publisher

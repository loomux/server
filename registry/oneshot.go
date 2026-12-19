package registry

// MaxOneShotOutput bounds the stdout a one-shot task keeps (LOOM-351,
// Task.Output): a review is text, and the output is also the dispatch's
// reply and a message in the conversation.
const MaxOneShotOutput = 128 << 10

// MaxCredentialValue bounds one vault secret (the credentials API refuses
// a longer one). A one-shot's output is read this much past what it keeps,
// so a secret crossing the cut is always whole in what is redacted
// (LOOM-351, review of #608).
const MaxCredentialValue = 64 << 10

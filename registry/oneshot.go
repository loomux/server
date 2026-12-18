package registry

// MaxOneShotOutput bounds the stdout a one-shot task keeps (LOOM-351,
// Task.Output): a review is text, and the output is also the dispatch's
// reply and a message in the conversation.
const MaxOneShotOutput = 128 << 10

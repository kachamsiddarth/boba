Tokens are the basic units of text that an LLM processes. They are not necessarily complete words; a token can represent a whole word, part of a word, punctuation, or even whitespace.

Normally, an LLM provider uses a tokenizer to convert text into token IDs. The number of generated token IDs determines the token count.

In Boba, we need to estimate token usage before sending a request because the Context Manager must ensure that the request fits within the configured context budget.

Our initial implementation uses a byte-based estimation strategy. It examines the UTF-8 size of messages and accounts for additional request components such as message roles, tool calls, arguments, tool definitions, and schemas.

This is an approximation, not the exact token count produced by the model's tokenizer. Actual token usage can be obtained from the provider's usage metadata after the request completes.

We use this abstraction so that we can later introduce model-specific tokenizers without changing the agent or Context Manager architecture.

one estimated token per UTF-8 byte + fixed framing overhead-->KEY MECHANISM
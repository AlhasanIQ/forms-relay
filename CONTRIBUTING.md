# Contributing

```sh
go test -race ./...
go vet ./...
gofmt -l .        # must print nothing
```

CI runs the same three checks.

Two rules shape most decisions in this codebase, and a change that breaks
either needs a strong argument:

1. **A control may refuse a bot, but must never quietly cost a person their
   message.** Anything that scores, routes or coalesces has to leave the
   submission stored and delivered somewhere.
2. **A submission that was answered `sent` is delivered.** New delivery paths
   go through the outbox, not around it.

A new destination is one file: implement `Destination` in `internal/forms`,
add its type to `newDestination` and to `Routing.validate`, and test it
against a local HTTP server or a fake, as `destination_test.go` does. Return a
`*DeliveryError` marked `Permanent` only when retrying cannot help.

Test fixtures use `example.com` addresses and the documentation IP ranges.
Never commit a real submission.

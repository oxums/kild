# Kild Workflows in Go

What a workflow is, its two rules, failures, undo and new versions are in the [README](../README.md) for all languages. This is how it is written in Go 1.25 and newer. It needs nothing but the standard library.

It has no tagged version yet. It is one file: copy [`workflow.go`](workflow.go) into a folder `workflow` of your app and import that. The button **workflow.go** on the empty **Workflows** page of Kild saves the one that fits your Kild.

```go
var Signup = workflow.New("signup", func(ctx context.Context, e workflow.Event) (any, error) {
	var in NewUser
	if err := e.Decode(&in); err != nil {
		return nil, err
	}
	user, err := workflow.Run(ctx, "create user", func(ctx context.Context) (User, error) {
		return db.CreateUser(ctx, in)
	})
	if err != nil {
		return nil, err
	}
	if err := workflow.Sleep(ctx, "wait a day", 24*time.Hour); err != nil {
		return nil, err
	}
	reply, err := workflow.WaitForEvent(ctx, "reply", "mail.replied", workflow.Match(user.ID), workflow.Timeout(72*time.Hour))
	if err != nil || reply != nil {
		return nil, err
	}
	return nil, workflow.Do(ctx, "remind", func(ctx context.Context) error {
		return mail.Remind(ctx, user, workflow.StepOf(ctx).Key)
	})
}, workflow.OnEvent("user.created"))

http.Handle(workflow.Path, workflow.Serve(Signup))
```

`Serve` gives an `http.Handler`, so it goes into every router (`r.Handle` in chi, `gin.WrapH`, `echo.WrapHandler`). Put it before anything that reads the body or asks for a sign-in.

## Steps

| | |
|---|---|
| `Run(ctx, name, fn, opts…)` | Any result that is JSON. `StepOf(ctx)` in `fn` gives `Key`, `Attempt` and `LastTry`. Options: `Retries`, `Timeout`, `Undo` |
| `Do(ctx, name, fn, opts…)` | The same for a function that only gives an error |
| `Sleep(ctx, name, d)`, `SleepUntil(ctx, name, t)` | |
| `WaitForEvent(ctx, name, event, opts…)` | An `*Event`, or `nil` when it did not come in time. Options: `Match`, `Timeout` |
| `Start(ctx, name, workflow, data, opts…)` | The id of the run. Options: `Key`, `Service` |
| `Call[T](ctx, name, workflow, data, opts…)` | Its result |
| `Send(ctx, name, event, data, opts…)` | The id of the event. Options: `Match`, `ID` |

Return the error of a step, as of any other call. When a step has no result yet, the function does not get past it: its goroutine ends there, and its defers run. It goes on from its start when Kild asks again.

**Steps side by side** are made with `All` and `Race`, each branch with the `ctx` it gets:

```go
err := workflow.All(ctx,
	func(ctx context.Context) error { return workflow.Do(ctx, "mail", sendMail) },
	func(ctx context.Context) error { return workflow.Do(ctx, "sms", sendSMS) },
)
```

The steps themselves run at the same time. The code between them takes turns, so branches may share variables without a lock. Do not use the `go` statement, a channel or an `errgroup` for that: which one comes first would be another one the next time, and the SDK refuses it. Inside of a step all of these are fine.

- **Do not hold a lock across a step.** A branch that waits for a step gives its turn to the next one, and if that wants the same lock, nobody goes on until the time for the code between the steps is over.
- **Keep defers short.** They run each time the function waits for a step, and when a branch has lost a `Race`, which waits for them. What should happen once belongs into a step.

The order of a `map` is another one each time too. Sort its keys before you make a step for each.

## What starts it, and limits

```go
workflow.New("sync", sync, workflow.OnQueue("customers"), workflow.OnCron("0 3 * * *", "Europe/Berlin"), workflow.Retries(3), workflow.Timeout(2*time.Minute),
	workflow.Limit{AtOnce: 2, Total: 50, Per: "event.data.customer"}, workflow.Rate{Starts: 100, Every: time.Hour})
```

## Failures

After its last try a step gives a `*workflow.StepError`, for `errors.As`. In a step, `return workflow.NoRetry(err)` when trying again does not help, and `workflow.RetryAfter(err, d)` to say when. A panic is a failure like an error.

```go
workflow.Run(ctx, "charge the card", charge, workflow.Undo(func(ctx context.Context, u workflow.Undoing[Charge]) error {
	return cards.Refund(ctx, order, workflow.StepOf(ctx).Key) // look first if u.Uncertain
}))
```

## From anywhere in the app

`StartRun(ctx, "signup", data, workflow.Key("ada"))` and `SendEvent(ctx, "user.created", data)`. They give a `*workflow.Error` with what to do.

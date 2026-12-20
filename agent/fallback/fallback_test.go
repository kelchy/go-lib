package fallback

import (
	"context"
	"errors"
	"testing"

	"github.com/kelchy/go-lib/agent"
)

// fake answers with text or fails with err, counting its calls.
type fake struct {
	text  string
	err   error
	calls int
	got   agent.Request
}

func (f *fake) Complete(_ context.Context, req agent.Request) (agent.Response, error) {
	f.calls++
	f.got = req
	if f.err != nil {
		return agent.Response{}, f.err
	}
	return agent.Response{Message: agent.Message{Role: agent.RoleAssistant, Content: f.text}}, nil
}

var errBusy = errors.New("503 high demand")

func TestNew_RequiresBothModels(t *testing.T) {
	if _, err := New(nil, &fake{}); err == nil {
		t.Fatal("nil primary accepted")
	}
	if _, err := New(&fake{}, nil); err == nil {
		t.Fatal("nil backup accepted")
	}
}

func TestComplete_UsesThePrimaryWhenItAnswers(t *testing.T) {
	primary, backup := &fake{text: "primary"}, &fake{text: "backup"}
	m, _ := New(primary, backup)
	res, err := m.Complete(context.Background(), agent.Request{System: "s"})
	if err != nil || res.Message.Content != "primary" || backup.calls != 0 {
		t.Fatalf("got %q %v, backup calls %d", res.Message.Content, err, backup.calls)
	}
}

func TestComplete_SendsTheSameRequestToTheBackupWhenThePrimaryFails(t *testing.T) {
	primary, backup := &fake{err: errBusy}, &fake{text: "backup"}
	var switched error
	m, _ := New(primary, backup, WithOnFallback(func(err error) { switched = err }))
	req := agent.Request{System: "s", Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}}}
	res, err := m.Complete(context.Background(), req)
	if err != nil || res.Message.Content != "backup" || !errors.Is(switched, errBusy) ||
		backup.got.System != "s" || len(backup.got.Messages) != 1 {
		t.Fatalf("got %q %v, switched %v, backup got %+v", res.Message.Content, err, switched, backup.got)
	}
}

func TestComplete_ReturnsBothErrorsWhenBothFail(t *testing.T) {
	errDown := errors.New("backup down")
	m, _ := New(&fake{err: errBusy}, &fake{err: errDown})
	if _, err := m.Complete(context.Background(), agent.Request{}); !errors.Is(err, errBusy) || !errors.Is(err, errDown) {
		t.Fatalf("got %v", err)
	}
}

func TestComplete_NeverFallsBackWhenTheCallerCancelled(t *testing.T) {
	backup := &fake{text: "backup"}
	m, _ := New(&fake{err: context.Canceled}, backup)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Complete(ctx, agent.Request{}); !errors.Is(err, context.Canceled) || backup.calls != 0 {
		t.Fatalf("got %v, backup calls %d", err, backup.calls)
	}
}

func TestComplete_FallsBackOnlyWhenShouldFallbackSays(t *testing.T) {
	errBad := errors.New("400 bad request")
	backup := &fake{text: "backup"}
	m, _ := New(&fake{err: errBad}, backup, WithShouldFallback(func(err error) bool { return errors.Is(err, errBusy) }))
	if _, err := m.Complete(context.Background(), agent.Request{}); !errors.Is(err, errBad) || backup.calls != 0 {
		t.Fatalf("got %v, backup calls %d", err, backup.calls)
	}
}

func TestComplete_NilShouldFallbackKeepsTheDefault(t *testing.T) {
	m, _ := New(&fake{err: errBusy}, &fake{text: "backup"}, WithShouldFallback(nil))
	res, err := m.Complete(context.Background(), agent.Request{})
	if err != nil || res.Message.Content != "backup" {
		t.Fatalf("got %q %v", res.Message.Content, err)
	}
}

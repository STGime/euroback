package cron

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type recorded struct {
	functionID, projectID, errMsg, method string
	status                                int
	logLines                              []byte
}

func recorderFor(got *[]recorded) func(context.Context, string, string, int, int, string, string, []byte) {
	return func(_ context.Context, fnID, projectID string, status, _ int, errMsg, method string, logLines []byte) {
		*got = append(*got, recorded{fnID, projectID, errMsg, method, status, logLines})
	}
}

func TestFunctionInvoker_RecordsInvocations(t *testing.T) {
	lines := `[{"level":"info","msg":"hi"}]`
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Function-Logs", base64.StdEncoding.EncodeToString([]byte(lines)))
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad input"}`))
	}))
	defer failing.Close()

	call := FunctionCall{ProjectID: "p1", SchemaName: "tenant_p1", FunctionID: "f1", FunctionName: "fn", FunctionVersion: 1}

	t.Run("success, default source", func(t *testing.T) {
		var got []recorded
		inv := &FunctionInvoker{RunnerURL: ok.URL, Record: recorderFor(&got)}
		if err := inv.Invoke(context.Background(), call); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].status != 200 || got[0].method != "CRON" || got[0].errMsg != "" ||
			got[0].functionID != "f1" || got[0].projectID != "p1" || string(got[0].logLines) != lines {
			t.Fatalf("recorded %+v", got)
		}
	})

	t.Run("4xx records the status, not the body", func(t *testing.T) {
		var got []recorded
		inv := &FunctionInvoker{RunnerURL: failing.URL, Record: recorderFor(&got)}
		c := call
		c.Source = "TRIGGER"
		err := inv.Invoke(context.Background(), c)
		var st *ErrFunctionStatus
		if !errors.As(err, &st) || st.Status != 400 {
			t.Fatalf("err = %v", err)
		}
		if len(got) != 1 || got[0].status != 400 || got[0].method != "TRIGGER" || got[0].errMsg != "" {
			t.Fatalf("recorded %+v", got)
		}
	})

	t.Run("5xx keeps the body as the error", func(t *testing.T) {
		boom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"crashed"}`))
		}))
		defer boom.Close()
		var got []recorded
		inv := &FunctionInvoker{RunnerURL: boom.URL, Record: recorderFor(&got)}
		_ = inv.Invoke(context.Background(), call)
		if len(got) != 1 || got[0].status != 500 || got[0].errMsg != `{"error":"crashed"}` {
			t.Fatalf("recorded %+v", got)
		}
	})

	t.Run("runner unreachable", func(t *testing.T) {
		var got []recorded
		inv := &FunctionInvoker{RunnerURL: "http://127.0.0.1:1", Record: recorderFor(&got)}
		if err := inv.Invoke(context.Background(), call); err == nil {
			t.Fatal("expected an error")
		}
		if len(got) != 1 || got[0].status != http.StatusBadGateway || got[0].errMsg == "" {
			t.Fatalf("recorded %+v", got)
		}
	})

	t.Run("no recorder, no function id", func(t *testing.T) {
		inv := &FunctionInvoker{RunnerURL: ok.URL}
		if err := inv.Invoke(context.Background(), call); err != nil {
			t.Fatal(err)
		}
		var got []recorded
		inv.Record = recorderFor(&got)
		c := call
		c.FunctionID = ""
		_ = inv.Invoke(context.Background(), c)
		if len(got) != 0 {
			t.Fatalf("recorded without a function id: %+v", got)
		}
	})
}

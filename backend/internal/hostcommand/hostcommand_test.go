package hostcommand

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestNormalizeListKinds(t *testing.T) {
	for _, kind := range []string{ServiceList, ProcessList, ContainerList} {
		got, err := Normalize(kind, json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if string(got) != `{}` {
			t.Fatalf("%s = %s", kind, got)
		}
		if _, err = Normalize(kind, json.RawMessage(`{"extra":1}`)); !errors.Is(err, ErrValidation) {
			t.Fatalf("%s accepted unknown field: %v", kind, err)
		}
	}
}

func TestNormalizeServicePayloads(t *testing.T) {
	got, err := Normalize(ServiceRestart, json.RawMessage(`{"name":"nginx.service"}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"name":"nginx.service"}` {
		t.Fatalf("normalized = %s", got)
	}
	for _, payload := range []string{
		`{"name":"nginx; rm -rf /"}`,
		`{"name":"nginx service"}`,
		`{"name":""}`,
		`{"name":"nginx","extra":1}`,
		`{"name":null}`,
		`[]`,
		`null`,
	} {
		if _, err = Normalize(ServiceStart, json.RawMessage(payload)); !errors.Is(err, ErrValidation) {
			t.Fatalf("payload %s accepted: %v", payload, err)
		}
	}
}

func TestNormalizeProcessAndContainerPayloads(t *testing.T) {
	if _, err := Normalize(ProcessKill, json.RawMessage(`{"pid":1}`)); !errors.Is(err, ErrValidation) {
		t.Fatalf("pid 1 accepted: %v", err)
	}
	if _, err := Normalize(ProcessKill, json.RawMessage(`{"pid":4242}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := Normalize(ContainerStart, json.RawMessage(`{"id":"a1b2c3"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := Normalize(ContainerStart, json.RawMessage(`{"id":"--all"}`)); !errors.Is(err, ErrValidation) {
		t.Fatalf("option-like container accepted: %v", err)
	}
	got, err := Normalize(ContainerLogs, json.RawMessage(`{"id":"web"}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"id":"web","tail":200}` {
		t.Fatalf("default tail = %s", got)
	}
	if _, err = Normalize(ContainerLogs, json.RawMessage(`{"id":"web","tail":5000}`)); !errors.Is(err, ErrValidation) {
		t.Fatalf("large tail accepted: %v", err)
	}
}

func TestNormalizeRejectsUnknownKind(t *testing.T) {
	if _, err := Normalize("shell.exec", json.RawMessage(`{}`)); !errors.Is(err, ErrValidation) {
		t.Fatalf("unknown kind accepted: %v", err)
	}
}

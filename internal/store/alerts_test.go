package store

import (
	"testing"
	"time"
)

func TestAlertLifecycle(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	a, err := s.RaiseAlert(Alert{Key: "auth:g", Severity: "critical", Title: "Reconnect", Message: "m", ProviderID: "g"})
	if err != nil || !a.Active() || a.Count != 1 || !a.NotifiedAt.IsZero() {
		t.Fatalf("%+v %v", a, err)
	}
	_ = s.MarkNotified("auth:g")
	now = now.Add(time.Hour)
	a, _ = s.RaiseAlert(Alert{Key: "auth:g", Severity: "critical", Title: "Reconnect", Message: "m2"})
	if a.Count != 2 || a.NotifiedAt.IsZero() || a.Message != "m2" {
		t.Fatalf("refresh: %+v", a)
	}
	if ok, _ := s.ResolveAlert("auth:g"); !ok {
		t.Fatal("resolve")
	}
	if ok, _ := s.ResolveAlert("auth:g"); ok {
		t.Fatal("double resolve")
	}
	if act, _ := s.Alerts(true, 10); len(act) != 0 {
		t.Fatal("resolved alert listed as active")
	}
	a, _ = s.RaiseAlert(Alert{Key: "auth:g", Severity: "critical", Title: "Reconnect", Message: "again"})
	if !a.Active() || !a.NotifiedAt.IsZero() {
		t.Fatalf("reopened alert must notify again: %+v", a)
	}
}

func TestJobRunsAndLogin(t *testing.T) {
	s := openTest(t)
	j, _ := s.JobRun("gc")
	if !j.NextAt.IsZero() {
		t.Fatal("new job")
	}
	next := time.Unix(1800000000, 0)
	_ = s.SaveJobRun(JobRun{Name: "gc", LastOK: true, NextAt: next})
	j, _ = s.JobRun("gc")
	if !j.LastOK || !j.NextAt.Equal(next) {
		t.Fatalf("%+v", j)
	}
	_, _ = s.EnsureProvider("p", "k", "d")
	_ = s.ConfirmLogin("p")
	if at, _ := s.LoginConfirmedAt("p"); at.IsZero() {
		t.Fatal("login not recorded")
	}
}

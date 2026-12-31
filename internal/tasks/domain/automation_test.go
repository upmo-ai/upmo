package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestTriggerAcceptsTheFourKinds(t *testing.T) {
	for _, kind := range []string{KindCron, KindEvent, KindWebhook, KindChannel} {
		got, err := Trigger(kind, "  0 9 * * 1  ", "UTC")
		if err != nil || got != "0 9 * * 1" {
			t.Fatalf("%s: %q %v", kind, got, err)
		}
	}
	if _, err := Trigger("manual", "daily", "UTC"); !errors.Is(err, ErrInput) {
		t.Fatalf("kind error = %v", err)
	}
}

func TestFillReplacesEverySlot(t *testing.T) {
	got, err := Fill("File the {{kind}} for {{client}}", map[string]string{
		"kind":   "receipts",
		"client": "Ada",
	})
	if err != nil || got != "File the receipts for Ada" {
		t.Fatalf("fill = %q %v", got, err)
	}
	if _, err := Fill("File the {{kind}}", map[string]string{}); !errors.Is(err, ErrSlot) {
		t.Fatalf("missing slot error = %v", err)
	}
	got, err = Fill("File the {{kind}}", map[string]string{"kind": "{ {no}}"})
	if err != nil || got != "File the { {no}}" {
		t.Fatalf("neutralised value = %q %v", got, err)
	}
}

func TestTimeZone(t *testing.T) {
	for _, zone := range []string{"", "Local", "Mars/Base", strings.Repeat("A", ZoneRunes+1)} {
		if got, err := TimeZone(zone); !errors.Is(err, ErrInput) {
			t.Fatalf("TimeZone(%q) = %q %v, want ErrInput", zone, got, err)
		}
	}
	got, err := TimeZone(" Europe/Berlin ")
	if err != nil || got != "Europe/Berlin" {
		t.Fatalf("TimeZone(\" Europe/Berlin \") = %q %v", got, err)
	}
}

func TestAutomationTextRefusesNUL(t *testing.T) {
	if _, err := AutomationName("a\x00b"); !errors.Is(err, ErrInput) {
		t.Fatalf("name error = %v", err)
	}
	if _, err := Trigger(KindCron, "a\x00b", "UTC"); !errors.Is(err, ErrInput) {
		t.Fatalf("spec error = %v", err)
	}
	if got, err := Fill("Report for {{region}}", map[string]string{"region": "EM\x00EA"}); !errors.Is(err, ErrSlot) {
		t.Fatalf("slot = %q %v, want %v", got, err, ErrSlot)
	}
}

func TestAutomationName(t *testing.T) {
	for _, name := range []string{"", "  ", strings.Repeat("n", NameRunes+1)} {
		if _, err := AutomationName(name); !errors.Is(err, ErrInput) {
			t.Fatalf("AutomationName(%q) = %v, want ErrInput", name, err)
		}
	}
	if got, err := AutomationName(" " + strings.Repeat("n", NameRunes) + " "); err != nil || got != strings.Repeat("n", NameRunes) {
		t.Fatalf("longest name = %q %v", got, err)
	}
}

func TestNotifyAcceptsTheThreeChoices(t *testing.T) {
	for _, in := range []struct{ raw, want string }{
		{"every", NotifyEvery}, {" report ", NotifyReport}, {"failures", NotifyFailures},
	} {
		if got, err := Notify(in.raw); err != nil || got != in.want {
			t.Fatalf("Notify(%q) = %q %v, want %q", in.raw, got, err, in.want)
		}
	}
	for _, raw := range []string{"", "none", "Every"} {
		if _, err := Notify(raw); !errors.Is(err, ErrInput) {
			t.Fatalf("Notify(%q) error = %v, want %v", raw, err, ErrInput)
		}
	}
}

func TestTriggerHTTPRefusesConnectorKinds(t *testing.T) {
	for _, in := range []struct{ kind, spec, want string }{
		{KindCron, " 0 9 * * 1-5 ", "0 9 * * 1-5"},
		{KindOnce, "2030-01-02T09:00:00Z", "2030-01-02T09:00:00Z"},
		{KindWebhook, "hook", "hook"},
	} {
		if got, err := TriggerHTTP(in.kind, in.spec, "UTC"); err != nil || got != in.want {
			t.Fatalf("TriggerHTTP(%s) = %q %v, want %q", in.kind, got, err, in.want)
		}
	}
	for _, kind := range []string{KindEvent, KindChannel, "manual"} {
		if _, err := TriggerHTTP(kind, "daily", "UTC"); !errors.Is(err, ErrInput) {
			t.Fatalf("TriggerHTTP(%s) error = %v, want %v", kind, err, ErrInput)
		}
	}
	if _, err := TriggerHTTP(KindCron, "*/5 * * * *", "UTC"); err == nil {
		t.Fatal("TriggerHTTP accepted a five-minute cron")
	}
}

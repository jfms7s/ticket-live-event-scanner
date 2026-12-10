package envconfig

import (
	"fmt"
	"os"
	"reflect"
	"testing"
)

// fatalCalled is the panic value the test fatalf raises.
type fatalCalled string

// expectFatal runs f with fatalf replaced and reports the fatal message, or
// "" when f returned normally.
func expectFatal(t *testing.T, f func()) (msg string) {
	t.Helper()
	old := fatalf
	fatalf = func(format string, args ...any) { panic(fatalCalled(fmt.Sprintf(format, args...))) }
	defer func() {
		fatalf = old
		if r := recover(); r != nil {
			m, ok := r.(fatalCalled)
			if !ok {
				panic(r)
			}
			msg = string(m)
		}
	}()
	f()
	return ""
}

func TestString(t *testing.T) {
	t.Setenv("ENVCONFIG_S", "")
	if got := String("ENVCONFIG_S", "def"); got != "def" {
		t.Errorf("unset: got %q, want def", got)
	}
	t.Setenv("ENVCONFIG_S", "v")
	if got := String("ENVCONFIG_S", "def"); got != "v" {
		t.Errorf("set: got %q, want v", got)
	}
}

func TestRequired(t *testing.T) {
	t.Setenv("ENVCONFIG_R", "v")
	if msg := expectFatal(t, func() {
		if got := Required("ENVCONFIG_R"); got != "v" {
			t.Errorf("got %q, want v", got)
		}
	}); msg != "" {
		t.Errorf("unexpected fatal: %s", msg)
	}
	t.Setenv("ENVCONFIG_R", "")
	if msg := expectFatal(t, func() { Required("ENVCONFIG_R") }); msg == "" {
		t.Error("missing required variable did not stop the process")
	}
}

func TestIntErr(t *testing.T) {
	const key = "ENVCONFIG_I"
	tests := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{"unset uses the default", "", 587, false},
		{"valid", "465", 465, false},
		{"zero", "0", 0, false},
		{"surrounding spaces", " 25 ", 25, false},
		{"unparsable", "1.5s", 0, true},
		{"embedded space", "58 7", 0, true},
		{"negative", "-1", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(key, tt.value)
			got, err := IntErr(key, 587)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("IntErr(%q) = %d, want an error", tt.value, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("IntErr(%q) = %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}

func TestIntErrNamesVariableAndValue(t *testing.T) {
	t.Setenv("REQUEST_DELAY_MS", "1.5s")
	_, err := IntErr("REQUEST_DELAY_MS", 1500)
	if err == nil || err.Error() != `environment variable REQUEST_DELAY_MS="1.5s" is not an integer` {
		t.Errorf("error = %v", err)
	}
}

func TestBool(t *testing.T) {
	const key = "ENVCONFIG_B"
	for _, tc := range []struct {
		value string
		set   bool
		want  bool
	}{
		{"", false, false},
		{"true", true, true},
		{"TRUE", true, true},
		{"1", true, true},
		{"false", true, false},
		{"0", true, false},
		{"yes", true, false},
	} {
		if tc.set {
			t.Setenv(key, tc.value)
		} else {
			os.Unsetenv(key)
		}
		if got := Bool(key); got != tc.want {
			t.Errorf("Bool(%q set=%v) = %v, want %v", tc.value, tc.set, got, tc.want)
		}
	}
}

func TestListErr(t *testing.T) {
	const key = "ENVCONFIG_L"
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{"single", "a@example.com", []string{"a@example.com"}},
		{"multiple", "a@example.com,b@example.com", []string{"a@example.com", "b@example.com"}},
		{"whitespace trimmed", " a@example.com , b@example.com ", []string{"a@example.com", "b@example.com"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			if got, err := ListErr(key); err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ListErr(%q) = %v, %v; want %v", tc.value, got, err, tc.want)
			}
		})
	}
	for _, v := range []string{"", " , ,"} {
		t.Setenv(key, v)
		if _, err := ListErr(key); err == nil {
			t.Errorf("ListErr(%q) accepted no value", v)
		}
	}
}

func TestUnset(t *testing.T) {
	t.Setenv("ENVCONFIG_SET", "x")
	t.Setenv("ENVCONFIG_EMPTY", "")
	got := Unset("ENVCONFIG_SET", "ENVCONFIG_EMPTY", "ENVCONFIG_NEVER_SET")
	want := []string{"ENVCONFIG_EMPTY", "ENVCONFIG_NEVER_SET"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Unset = %v, want %v", got, want)
	}
	if got := Unset("ENVCONFIG_SET"); got != nil {
		t.Errorf("Unset(set key) = %v, want nil", got)
	}
}

func TestIntErrAndListErrReturnTheProblem(t *testing.T) {
	t.Setenv("ENVCONFIG_N", "x")
	if _, err := IntErr("ENVCONFIG_N", 1); err == nil {
		t.Error("IntErr accepted a non-integer")
	}
	t.Setenv("ENVCONFIG_N", "-1")
	if _, err := IntErr("ENVCONFIG_N", 1); err == nil {
		t.Error("IntErr accepted a negative number")
	}
	t.Setenv("ENVCONFIG_N", "")
	if n, err := IntErr("ENVCONFIG_N", 7); err != nil || n != 7 {
		t.Errorf("IntErr(unset) = %d, %v; want the default", n, err)
	}
	t.Setenv("ENVCONFIG_L", " , ")
	if _, err := ListErr("ENVCONFIG_L"); err == nil {
		t.Error("ListErr accepted a list with no value")
	}
	t.Setenv("ENVCONFIG_L", "a, b")
	if got, err := ListErr("ENVCONFIG_L"); err != nil || !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("ListErr = %v, %v", got, err)
	}
}

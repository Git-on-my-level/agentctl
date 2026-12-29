package adapter

import (
	"errors"
	"testing"
)

func TestProcPIDNamespaceRejectsInheritedAndUnavailableViews(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		self, view uint64
		fail       string
		valid      bool
	}{
		{"matching", 7, 7, "", true},
		{"inherited_ancestor", 7, 8, "", false},
		{"unknown", 0, 0, "", false},
		{"self_hidden", 7, 7, "/proc/self/ns/pid", false},
		{"init_hidden", 7, 7, "/proc/1/ns/pid", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			got, err := ProcPIDNamespace(func(path string) (uint64, error) {
				if path == scenario.fail {
					return 0, errors.New("unavailable")
				}
				switch path {
				case "/proc/self/ns/pid":
					return scenario.self, nil
				case "/proc/1/ns/pid":
					return scenario.view, nil
				default:
					t.Fatalf("unexpected path %s", path)
					return 0, nil
				}
			})
			if scenario.valid {
				if err != nil || got != scenario.self {
					t.Fatalf("valid view: inode=%d err=%v", got, err)
				}
			} else if err == nil || got != 0 {
				t.Fatalf("unsafe view accepted: inode=%d err=%v", got, err)
			}
		})
	}
}

func TestProcOwnPIDNamespaceValidatesNSpidWithoutPIDOne(t *testing.T) {
	readStatus := func(body string) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if path != "/proc/self/status" {
				return nil, errors.New("unexpected read: " + path)
			}
			return []byte(body), nil
		}
	}
	statSelf := func(ino uint64) func(string) (uint64, error) {
		return func(path string) (uint64, error) {
			if path != "/proc/self/ns/pid" {
				return 0, errors.New("must not stat " + path)
			}
			return ino, nil
		}
	}

	got, err := ProcOwnPIDNamespace(42, readStatus("Name:\tagentctl\nPid:\t42\nNSpid:\t42\n"), statSelf(4026532353))
	if err != nil || got != 4026532353 {
		t.Fatalf("valid own namespace failed: got=%d err=%v", got, err)
	}
	for _, tc := range []struct {
		name   string
		status string
		ino    uint64
	}{
		{"inherited_ancestor", "Pid:\t42\nNSpid:\t1000\t42\n", 4026532353},
		{"pid_mismatch", "Pid:\t99\nNSpid:\t99\n", 4026532353},
		{"missing_nspid", "Pid:\t42\n", 4026532353},
		{"zero_inode", "Pid:\t42\nNSpid:\t42\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ProcOwnPIDNamespace(42, readStatus(tc.status), statSelf(tc.ino)); err == nil || got != 0 {
				t.Fatalf("expected error for %s, got=%d err=%v", tc.name, got, err)
			}
		})
	}
}

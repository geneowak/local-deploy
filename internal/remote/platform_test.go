package remote

import "testing"

func TestPlatformFromUname(t *testing.T) {
	for uname, want := range map[string]string{
		"x86_64\n": "linux/amd64", "amd64": "linux/amd64",
		"aarch64": "linux/arm64", "arm64": "linux/arm64",
		"armv7l": "linux/arm/v7", "armhf": "linux/arm/v7",
	} {
		if got, err := platformFromUname(uname); err != nil || got != want {
			t.Errorf("platformFromUname(%q) = %q, %v; want %q", uname, got, err, want)
		}
	}
	if _, err := platformFromUname("mips"); err == nil {
		t.Error("platformFromUname(mips) succeeded")
	}
}

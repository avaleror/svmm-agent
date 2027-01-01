package libvirt

import (
	"errors"
	"fmt"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
)

// A refused pool or disk says what it is, not "invalid VM spec", and is still INVALID_PARAMS.
func TestInvalidKindNamesWhatWasRefused(t *testing.T) {
	cases := map[error]string{
		errInvalidPool:      "invalid pool: a pool named \"p\" exists",
		errInvalidDisk:      "invalid disk: a pool named \"p\" exists",
		errInvalidVolume:    "invalid volume: a pool named \"p\" exists",
		errInvalidNetwork:   "invalid network: a pool named \"p\" exists",
		errInvalidInterface: "invalid network interface: a pool named \"p\" exists",
		errInvalidShare:     "invalid shared directory: a pool named \"p\" exists",
	}
	for kind, want := range cases {
		err := fmt.Errorf("%w: a pool named %q exists", kind, "p")
		if err.Error() != want {
			t.Errorf("message = %q, want %q", err.Error(), want)
		}
		if !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%v is not an ErrInvalidSpec", err)
		}
	}
}

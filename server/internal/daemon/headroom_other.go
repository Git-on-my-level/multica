//go:build !linux && !darwin

package daemon

import (
	"context"
	"errors"
)

var errHeadroomUnsupported = errors.New("headroom sampling unsupported on this OS")

func newOSHeadroomSampler() HeadroomSampler {
	return func(_ context.Context) (HeadroomSample, error) {
		return HeadroomSample{}, errHeadroomUnsupported
	}
}

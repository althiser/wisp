//go:build !windows

package certstore

import "crypto/tls"

// List is not available off Windows.
func List(Store) ([]Cert, error) { return nil, ErrUnsupported }

// Load is not available off Windows.
func Load(Store, string) (*tls.Certificate, error) { return nil, ErrUnsupported }

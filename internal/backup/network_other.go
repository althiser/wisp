//go:build !windows

package backup

import "errors"

type noNetwork struct{}

func (noNetwork) Connect(share, user, password string) (func() error, error) {
	return nil, errors.New("network folders need Windows")
}

func defaultConnector() Connector { return noNetwork{} }

func defaultDriveType(root string) uint32 { return driveFixed }

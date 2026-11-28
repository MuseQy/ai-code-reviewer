package model

import "errors"

var (
	ErrDeliveryConflict   = errors.New("delivery reused with different input")
	ErrDeliveryInProgress = errors.New("delivery is being submitted")
)

package dispatch

import "time"

const (
	DefaultRadiusKM        = 10.0
	DefaultRiderStaleAfter = 60 * time.Second
	DefaultOfferTTL        = 30 * time.Second
	DefaultPollInterval    = 500 * time.Millisecond
	DefaultBatchSize       = 10
	DefaultRetryDelay      = 5 * time.Second
)

type JobStatus string

const (
	JobStatusPending   JobStatus = "PENDING"
	JobStatusDone      JobStatus = "DONE"
	JobStatusCancelled JobStatus = "CANCELLED"
)

type OfferStatus string

const (
	OfferStatusPending  OfferStatus = "PENDING"
	OfferStatusAccepted OfferStatus = "ACCEPTED"
	OfferStatusExpired  OfferStatus = "EXPIRED"
)

type AssignmentStatus string

const (
	AssignmentStatusAssigned  AssignmentStatus = "ASSIGNED"
	AssignmentStatusPickedUp  AssignmentStatus = "PICKED_UP"
	AssignmentStatusDelivered AssignmentStatus = "DELIVERED"
)

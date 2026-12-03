package domain

import (
	"fmt"
	"net/mail"
	"regexp"
	"time"
	"unicode/utf8"
)

type Channel string

const (
	SMS   Channel = "sms"
	Email Channel = "email"
	Push  Channel = "push"
)

var AllChannels = []Channel{SMS, Email, Push}

func (c Channel) valid() bool { return c == SMS || c == Email || c == Push }

type Priority string

const (
	High   Priority = "high"
	Normal Priority = "normal"
	Low    Priority = "low"
)

// Rank is used for ordering in the queue: lower runs first.
func (p Priority) Rank() int {
	switch p {
	case High:
		return 0
	case Low:
		return 2
	default:
		return 1
	}
}

type Status string

const (
	Pending    Status = "pending"
	Processing Status = "processing"
	Sent       Status = "sent"
	Failed     Status = "failed"
	Cancelled  Status = "cancelled"
)

type Notification struct {
	ID                string     `json:"id"`
	BatchID           *string    `json:"batch_id,omitempty"`
	IdempotencyKey    *string    `json:"idempotency_key,omitempty"`
	To                string     `json:"to"`
	Channel           Channel    `json:"channel"`
	Content           string     `json:"content"`
	Priority          Priority   `json:"priority"`
	Status            Status     `json:"status"`
	Attempts          int        `json:"attempts"`
	MaxAttempts       int        `json:"max_attempts"`
	ScheduledAt       *time.Time `json:"scheduled_at,omitempty"`
	NextAttemptAt     time.Time  `json:"next_attempt_at"`
	ProviderMessageID *string    `json:"provider_message_id,omitempty"`
	LastError         *string    `json:"last_error,omitempty"`
	CorrelationID     string     `json:"correlation_id"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	SentAt            *time.Time `json:"sent_at,omitempty"`
}

type QueueStat struct {
	Channel  string `json:"channel"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
	Count    int64  `json:"count"`
}

type CreateRequest struct {
	To          string
	Channel     string
	Content     string
	Priority    string
	ScheduledAt *time.Time
}

type FieldError struct {
	Index   int    `json:"index"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

var e164 = regexp.MustCompile(`^\+[1-9]\d{7,14}$`)

// Max content length (in characters) per channel.
var maxContent = map[Channel]int{SMS: 1600, Email: 100000, Push: 4096}

func Validate(r CreateRequest, now time.Time) []FieldError {
	var errs []FieldError
	add := func(field, msg string) { errs = append(errs, FieldError{Field: field, Message: msg}) }

	ch := Channel(r.Channel)
	validChannel := ch.valid()
	if !validChannel {
		add("channel", "must be one of: sms, email, push")
	}

	if r.To == "" {
		add("to", "required")
	} else if validChannel {
		switch ch {
		case SMS:
			if !e164.MatchString(r.To) {
				add("to", "must be an E.164 phone number, e.g. +905551234567")
			}
		case Email:
			if _, err := mail.ParseAddress(r.To); err != nil {
				add("to", "invalid email address")
			}
		case Push:
			if len(r.To) > 512 {
				add("to", "device token too long (max 512)")
			}
		}
	}

	if r.Content == "" {
		add("content", "required")
	} else if validChannel {
		if n := utf8.RuneCountInString(r.Content); n > maxContent[ch] {
			add("content", fmt.Sprintf("too long for %s: max %d characters, got %d", ch, maxContent[ch], n))
		}
	}

	switch Priority(r.Priority) {
	case High, Normal, Low, "":
	default:
		add("priority", "must be one of: high, normal, low")
	}

	if r.ScheduledAt != nil && !r.ScheduledAt.After(now) {
		add("scheduled_at", "must be in the future")
	}
	return errs
}

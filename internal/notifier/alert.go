package notifier

import (
	"errors"
	"fmt"
	"html"
	"log"
	"time"
)

// emailTimeout bounds an alert email: net/smtp has no timeout itself.
const emailTimeout = 30 * time.Second

// Record adds a system alert to the web notifications. level is one of
// "success", "warning" and "error".
func (n *Notifier) Record(level, title, message string) error {
	return n.db.InsertNotification(0, level, title+" - "+message)
}

// Deliver sends a system alert to the configured external channels and
// waits for the outcome. It fails only if every configured channel
// failed, so that a retry does not repeat a delivered alert forever.
// Errors never contain the webhook URL or the SMTP password.
func (n *Notifier) Deliver(level, title, message string) error {
	color := 3066993
	switch level {
	case "warning":
		color = 15105570
	case "error":
		color = 15158332
	}

	var errs []error
	channels := 0
	if n.cfg.DiscordWebhookURL != "" {
		channels++
		payload := Payload{Embeds: []Embed{{Title: title, Description: message, Color: color}}}
		if n.serverName != "" {
			payload.Username = fmt.Sprintf("Hermes - %s", n.serverName)
		}
		if err := postDiscord(n.cfg.DiscordWebhookURL, payload); err != nil {
			errs = append(errs, fmt.Errorf("discord: %w", err))
		}
	}
	if n.cfg.SMTPHost != "" && n.cfg.SMTPUser != "" {
		channels++
		done := make(chan error, 1)
		go func() { done <- n.mailSystem(html.EscapeString(title), html.EscapeString(message)) }()
		select {
		case err := <-done:
			if err != nil {
				errs = append(errs, fmt.Errorf("email: %w", err))
			}
		case <-time.After(emailTimeout):
			errs = append(errs, errors.New("email: timed out"))
		}
	}

	err := errors.Join(errs...)
	if err != nil && len(errs) < channels {
		log.Printf("Failed to deliver alert on some channels: %v", err)
		return nil
	}
	return err
}

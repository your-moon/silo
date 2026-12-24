package gitlab

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode"
)

// GitLab says why it refuses, which saves a search. Its words are shown on a page without a login, so they are cut
// short and cleared of anything secret.

var (
	queryPart = regexp.MustCompile(`\?[^\s"']*=[^\s"']*`)
	tokenLike = regexp.MustCompile(`\bgl[a-z]{2,}-[A-Za-z0-9_.-]{8,}`)
)

// refusal reads the message of an answer that is not 200, in any of the shapes GitLab gives it.
func refusal(token string, body io.Reader) string {
	var a struct {
		Message     any    `json:"message"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
		Errors      []struct{ Message string }
	}
	if json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&a) != nil {
		return "" // not JSON: a proxy's page says nothing worth showing
	}
	msg, _ := a.Message.(string)
	if len(a.Errors) > 0 {
		msg = a.Errors[0].Message
	}
	for _, m := range []string{a.Description, a.Error} {
		if msg == "" {
			msg = m
		}
	}
	return said(token, msg)
}

// said is ": " and GitLab's words, empty without any.
func said(token, msg string) string {
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "…")
	}
	msg = tokenLike.ReplaceAllString(queryPart.ReplaceAllString(msg, ""), "…")
	msg = strings.Join(strings.FieldsFunc(msg, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }), " ")
	if r := []rune(msg); len(r) > maxSaid {
		msg = string(r[:maxSaid-1]) + "…"
	}
	if msg = strings.TrimRight(msg, ". "); msg == "" {
		return ""
	}
	return ": " + msg
}

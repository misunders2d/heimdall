package router

import (
	"regexp"
	"strings"
	"unicode"
)

// Owner, MEL-890: in shared Slack conversations an answer watch covers only
// questions explicitly addressed to the owner: "only questions explicilty
// addressed to me ('sergey' or tag) should get answers".

var (
	slackUserMention = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^>]*)?>`)
	codeBlock        = regexp.MustCompile("(?s)```.*?```")
	codeSpan         = regexp.MustCompile("`[^`\n]*`")
	sentenceEnd      = regexp.MustCompile(`[.!?…]+\s+`)
	greeting         = regexp.MustCompile(`(?i)^(?:(?:hi|hey|hello|yo|dear|ok|okay|so|also|and|btw|pls|please|morning|good morning|thanks|thank you)(?:\s*[,!.:;-]\s*|\s+))+`)
	mentionRun       = regexp.MustCompile(`^(?:[\x01\x02](?:\s*,\s*|\s+and\s+|\s*&\s*|\s+|$))+`)
)

const (
	ownerMark = "\x01" // the owner's Slack mention
	otherMark = "\x02" // anyone else's
)

// ownerAddressed reports whether a shared Slack post addresses the owner
// directly. Only the post's own text counts: quoted lines, everything after
// a ">>>" block quote and code are ignored, and forwarded content never
// reaches it. The owner is addressed by their Slack mention, or by their
// first name used as a direct address:
// starting a sentence ("Sergey, …", "Hi Sergey", "Sergey can you …"), set
// off by a comma ("…, Sergey?") or ending a sentence after a comma. A
// mention also counts ending a sentence ("… <@owner>?") or in a leading
// group of mentions. Passing references ("ask Sergey", "Sergey's file",
// "Sergey said") and posts led by someone else's mention do not count.
func ownerAddressed(text, ownerID, ownerName string) bool {
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ">>>") {
			break // a block quote runs to the end of the post
		}
		if !strings.HasPrefix(trimmed, ">") {
			kept = append(kept, line)
		}
	}
	text = strings.Join(kept, "\n")
	text = codeSpan.ReplaceAllString(codeBlock.ReplaceAllString(text, " "), " ")
	text = strings.NewReplacer(ownerMark, " ", otherMark, " ").Replace(text)
	text = slackUserMention.ReplaceAllStringFunc(text, func(m string) string {
		if ownerID != "" && slackUserMention.FindStringSubmatch(m)[1] == ownerID {
			return ownerMark
		}
		return otherMark
	})
	addr := regexp.QuoteMeta(ownerMark)
	if name := firstName(ownerName); name != "" {
		addr = `(?:` + addr + `|@?` + regexp.QuoteMeta(name) + `)`
	}
	end := `[\s?!.…:)]*$`
	leadName := regexp.MustCompile(`(?i)^` + addr + `(?:$|\s*[,:;!?]|\s+[-–—]|\s+(?:please|pls|can you|could you|would you|will you|do you|did you|are you|have you|should we|should i|what|when|where|why|how|which|who|any)(?:$|[^\p{L}]))`)
	trailing := regexp.MustCompile(`(?i)(?:,\s*` + addr + `|` + regexp.QuoteMeta(ownerMark) + `)` + end)
	enclosed := regexp.MustCompile(`(?i),\s*` + addr + `\s*,`)
	for _, line := range strings.Split(text, "\n") {
		for _, s := range splitSentences(line) {
			s = strings.TrimSpace(greeting.ReplaceAllString(strings.TrimSpace(s), ""))
			if run := mentionRun.FindString(s); run != "" {
				if strings.Contains(run, ownerMark) {
					return true
				}
				continue // led by someone else's mention: addressed to them
			}
			if leadName.MatchString(s) || trailing.MatchString(s) || enclosed.MatchString(s) {
				return true
			}
		}
	}
	return false
}

func splitSentences(line string) []string {
	var out []string
	for {
		loc := sentenceEnd.FindStringIndex(line)
		if loc == nil {
			return append(out, line)
		}
		out = append(out, line[:loc[1]])
		line = line[loc[1]:]
	}
}

// firstName is the leading run of letters of a Slack display name.
func firstName(name string) string {
	name = strings.TrimSpace(name)
	end := strings.IndexFunc(name, func(r rune) bool { return !unicode.IsLetter(r) })
	if end >= 0 {
		name = name[:end]
	}
	if len([]rune(name)) < 2 {
		return ""
	}
	return name
}

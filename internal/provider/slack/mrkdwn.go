package slack

import "strings"

// entities are the only three escapes Slack's mrkdwn uses: a literal '&', '<' and '>' in a
// message are sent as these, so that a raw '<' always begins a control sequence
// (https://docs.slack.dev/messaging/formatting-message-text/). A Replacer makes one pass, so
// "&amp;lt;" becomes "&lt;" and not "<".
var entities = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">")

// unwrapMrkdwn turns the text of a Slack message into what its author wrote, before the masker
// reads it: every <...> control sequence is replaced by its readable form, and the three entities
// are unescaped.
//
// # Why this happens before masking, in the normalizer
//
// The masker (internal/pipeline, ADR 12 decision 5) reads text the way a person writes it, and
// Slack's wire form hides values from it. Slack turns a phone number somebody typed into
// "<tel:5550101234|555-010-1234>", and the masker masks the label it can see while the target, a
// bare run of digits, is never a telephone number to it, by design: so the number would reach the
// sink in the clear beside its own placeholder. A mailto link is the same address twice, and an
// address escaped as "&lt;ben@example.com&gt;" is not where the masker expects it either. So the
// normalizer unwraps first, and masking, which runs after it, sees the plain text.
//
// The readable form of each sequence:
//
//   - <https://x|label> is "label (https://x)", and <https://x> or <https://x|https://x> is
//     "https://x". Nothing a link points at is dropped, because it may be the content.
//   - <mailto:a@b|label> is "label (a@b)", and <mailto:a@b> or <mailto:a@b|a@b> is "a@b": the
//     scheme goes, so the address stands on its own for the masker.
//   - <tel:digits|label> is "label". A telephone link's target is the label's own number
//     re-spelled as bare digits, which the masker can never recognize, so keeping it would keep
//     the one copy of the number masking cannot reach.
//   - <tel:...> with no label is the target as an international number, "+" and its digits, when
//     it is one: the masker recognizes that spelling. Anything else is "[phone]" and the number is
//     dropped. Slack's own clients always send a label, and a bot need not; a bare national
//     number ("<tel:5550101234>") is a run of digits the masker never masks, and re-grouping it
//     into a spelling it would mask means guessing where the groups go, so it fails closed
//     instead. See telephone.
//   - <@U123> and <@U123|name> are "@U123" and "@name", <#C123> and <#C123|name> are "#C123" and
//     "#name": a mention keeps its sigil, so it still reads as one.
//   - <!here>, <!channel> and <!everyone> are "@here", "@channel" and "@everyone"; any other
//     <!...> (a user group, a date) is its label, which Slack sends as the fallback text.
//
// A '<' with no '>' after it is left as it stands. The scan is one pass, linear in the text, and
// what it builds is never longer than its input: "<t|l>" and "l (t)" are the same length, every
// other form is shorter ("[phone]" is seven bytes, and so is the shortest "<tel:x>" it can stand
// for), and an entity is longer than the character it stands for.
func unwrapMrkdwn(s string) string {
	if !strings.ContainsAny(s, "<&") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for {
		open := strings.IndexByte(s, '<')
		if open < 0 {
			b.WriteString(entities.Replace(s))
			return b.String()
		}
		closing := strings.IndexByte(s[open+1:], '>')
		if closing < 0 {
			b.WriteString(entities.Replace(s))
			return b.String()
		}
		b.WriteString(entities.Replace(s[:open]))
		b.WriteString(readable(s[open+1 : open+1+closing]))
		s = s[open+1+closing+1:]
	}
}

// readable is the text one control sequence stands for. seq is what was between '<' and '>'.
func readable(seq string) string {
	target, label, _ := strings.Cut(seq, "|")
	target, label = entities.Replace(target), entities.Replace(label)
	switch {
	case strings.HasPrefix(target, "@"):
		return "@" + firstOf(label, target[1:])
	case strings.HasPrefix(target, "#"):
		return "#" + firstOf(label, target[1:])
	case strings.HasPrefix(target, "!"):
		switch name := target[1:]; name {
		case "here", "channel", "everyone":
			return "@" + name
		default:
			return label
		}
	case strings.HasPrefix(target, "tel:"):
		if label != "" {
			return label
		}
		return telephone(strings.TrimPrefix(target, "tel:"))
	case strings.HasPrefix(target, "mailto:"):
		return labelled(label, strings.TrimPrefix(target, "mailto:"))
	default:
		return labelled(label, target)
	}
}

// telephone is what a telephone link with no label reads as: "+" and the digits when the target
// is a global number in the sense of RFC 3966 (a '+', then 8 to 15 digits, the first not a zero,
// with only the visual separators '-', '.', '(' and ')' between them), which is the spelling the
// masker's international rule recognizes; "[phone]" for anything else; and nothing for an empty
// target. A parameter (";ext=12") is not a digit, so a target that carries one is "[phone]" too.
//
// It never hands the masker a number it might miss. Every result is either a spelling the
// masker masks or one that carries no digits at all.
func telephone(target string) string {
	if target == "" {
		return ""
	}
	rest, global := strings.CutPrefix(target, "+")
	var digits []byte
	for i := range len(rest) {
		switch c := rest[i]; {
		case c >= '0' && c <= '9':
			digits = append(digits, c)
		case c == '-' || c == '.' || c == '(' || c == ')':
		default:
			return telephoneWord
		}
	}
	if !global || len(digits) < 8 || len(digits) > 15 || digits[0] == '0' {
		return telephoneWord
	}
	return "+" + string(digits)
}

// telephoneWord stands for a telephone link whose number this package will not pass on, because
// the masker could not be relied on to recognize it.
const telephoneWord = "[phone]"

// labelled is a link's label with what it points at beside it, or the target alone when there is
// no label or the label says the same thing.
func labelled(label, target string) string {
	if label == "" || label == target {
		return target
	}
	return label + " (" + target + ")"
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

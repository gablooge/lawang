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
//   - <tel:...> with no label is "[phone]", and the number is dropped. Slack's own clients
//     always send a label, and a bot need not. No spelling of the bare target is one the masker
//     catches in every context, so none is passed on. See telephone.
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

// telephone is what a telephone link with no label reads as: nothing for an empty target, and
// "[phone]" for every other target. No digit of the target is ever passed on.
//
// The masker is not asked to catch the number, because it would not always catch it, and the
// masker is not this package's to change. Once the '<' and '>' are gone, the text around the link
// decides whether the masker's boundary rule accepts a match: "call<tel:+15550101234>now" would
// unwrap to a number glued to two letters, two links back to back to
// "+15550101234+15550105678", and the masker refuses the first and the second number. Padding
// does not rescue it either: the international pattern is a shape of digit groups, so a '+' and
// thirteen digits written together are matched one digit short and refused at the same rule,
// between two spaces. Spelling the number so the masker would always catch it means choosing
// where its groups go, a guess about a number nobody wrote out. So the cost is paid here, where
// it is safe in every context: a label-less number is not in the redaction map, and the record
// says only that a number was there. TestATelLinkWithNoLabelIsNeverInTheClear, in
// internal/pipeline, runs this through the real masker in every context.
func telephone(target string) string {
	if target == "" {
		return ""
	}
	return telephoneWord
}

// telephoneWord stands for a telephone link with no label, whose number this package never
// passes on.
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

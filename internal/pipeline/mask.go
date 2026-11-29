package pipeline

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// secretKind is a class of value the masker recognizes. The three of them are the conservative regex
// baseline of architecture section 7: an email address, a telephone number and an IBAN. The
// strings are what the redaction_map.kind column holds, and its CHECK is the same closed set.
type secretKind string

// The kinds the masker recognizes.
const (
	kindEmail secretKind = "email"
	kindPhone secretKind = "phone"
	kindIBAN  secretKind = "iban"
)

// foundSecret is one value the masker found, and the unit the redaction map is keyed by: one token
// stands for one (kind, value) within one tenant, so the same address reads as the same
// placeholder everywhere in that tenant's records.
type foundSecret struct {
	Kind  secretKind
	Value string
}

// ErrMaskedTooLong reports a field that masking pushed past the record format's limit.
//
// A placeholder is longer than most of what it replaces, so a title or a text that the normalizer
// cut to exactly the limit can outgrow it here. The alternative to failing would be to cut the
// masked text down, which loses somebody's content silently, or to leave the field unmasked,
// which is the one thing this stage exists to prevent. So it fails, and the fix is on the
// normalizer: cut the text further.
var ErrMaskedTooLong = errors.New("pipeline: masking made the field longer than the format allows")

// maxSecretBytes is the longest value the masker will keep. It is the redaction_map.value CHECK,
// and a candidate longer than this is not one of the three things the masker knows: RFC 5321 caps
// a deliverable path at 256 bytes, and a telephone number and an IBAN are shorter again.
//
// The patterns do not enforce it. ibanRe is bounded by its own construction, but emailRe is not:
// its local part and its domain repetition both repeat without a limit, and a match of 613 bytes
// comes out of 600 "a" followed by "@example.test". So appendMatches drops an over-long candidate
// rather than letting the CHECK refuse the insert later, and that guard is live, not dead.
// internationalPhoneRe is unbounded too, on purpose (it takes the whole run, see there), but
// validPhone refuses any match of it that long, since a match holds a digit for every three
// bytes at worst and so far more than fifteen of them. What appendInternationalPhones may take
// from such a run instead is a leading part of at most fifteen digits, which is short, and the
// national matches after it, which nationalPhoneRe bounds.
const maxSecretBytes = 512

// An email address, conservatively. The local part is the characters that are common in real
// addresses rather than everything RFC 5322 permits, and the domain must have at least one dot
// and end in two or more letters, which is what keeps "user@example" and "@handle" out.
//
// It matches inside a URL and inside a display name on purpose ("https://x.test/u/jane@a.test",
// "Jane Doe <jane@a.test>"): an address is an address wherever it is written, and the characters
// that begin those contexts ("/", "<") are not in the local-part class, so the match starts at
// the address.
var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@(?:[A-Za-z0-9](?:[A-Za-z0-9\-]*[A-Za-z0-9])?\.)+[A-Za-z]{2,24}`)

// A telephone number, in the two spellings worth recognizing, internationalPhoneRe and
// nationalPhoneRe:
//
//   - international: a plus and a digit that is not zero, then the WHOLE run of digits and
//     separators that follows, with one or two separator characters between groups
//     ("+62 812-3456-7890", "+1 (555) 010-1234", "+442079460958", "+49 30 123456789");
//   - grouped national: three or four digits, optionally in parentheses, then two or three more
//     such groups, each behind one separator ("0812-3456-7890", "(555) 010-1234",
//     "555.010.1234").
//
// The patterns are the shape only, and they are deliberately loose: a bare run of digits with no
// plus in front is never a phone number here, whatever its length (an id, an epoch and an amount
// are bare runs of digits too), but everything else is left to validPhone, which is where the
// rules that keep an address, a version and a date out actually live. Read that function before
// trusting these.
//
// The international pattern takes the whole run because Go's regexp returns the first match it
// finds and never a second one (issue #89). Each alternative has exactly one way to match any
// text, because every repetition in it stops only at a character it cannot continue with (a digit
// run at a separator, a separator at a digit), so its first match is its longest. The rules that
// decide what that run is, and so what a plus in ordinary text costs, are ADR 12 section 5's and
// are written there: the whole run is judged, a separator run is at most two characters, a group
// is two digits or more except right after a country code of one to three digits, no country code
// begins with zero, a run of more than fifteen digits is cut only before a second number that the
// national rule accepts and is otherwise refused whole (appendInternationalPhones), and a national
// number inside a refused run is judged on its own terms. The two alternatives agree wherever
// both match, and the first, when it matches at all, matches at least as far, which is why it
// comes first.
//
// The two are separate patterns, scanned one after the other, and not two arms of one. A scan
// does not look inside a match it has already made, and a run this pattern takes whole can be
// refused whole ("x+1 555-010-1234" is glued to a word). As two, the national pattern reads the
// same text on its own terms, and the overlap rule in findSecrets keeps the international match
// wherever both are taken. A national match never begins with a plus, so the two never begin at
// the same byte, and boundedBy refuses one that begins right after a plus.
var (
	internationalPhoneRe = regexp.MustCompile(`\+(?:[1-9][0-9]{0,2}[ .()\-]{1,2}[0-9]+|[1-9][0-9]*)(?:[ .()\-]{1,2}[0-9]{2,})*`)
	nationalPhoneRe      = regexp.MustCompile(`\(?[0-9]{3,4}\)?[ .\-][0-9]{3,4}[ .\-][0-9]{3,4}(?:[ .\-][0-9]{2,4})?`)
)

// An IBAN, in the two spellings a person writes: all together, or in groups of four separated by
// single spaces. Uppercase only, which is how an IBAN is written.
//
// The pattern is only the shape. What decides is the ISO 7064 mod-97 check below, which is why
// this pattern can afford to be loose: a string of the right shape passes only if its check
// digits are right, so the masker does not have to guess whether an uppercase token is a bank
// account.
var ibanRe = regexp.MustCompile(`[A-Z]{2}[0-9]{2}(?: [A-Z0-9]{4}){2,7}(?: [A-Z0-9]{1,3})?|[A-Z]{2}[0-9]{2}[A-Z0-9]{11,30}`)

// span is one stretch of a string that will be replaced.
type span struct {
	start, end int
	secret     foundSecret
}

// textScan is one string together with everything the masker found in it. Finding and replacing
// are two steps because the token that replaces a value comes from the database (see redactor): the
// pure part is here and is tested on its own, with no database in sight.
type textScan struct {
	text  string
	spans []span
}

// findSecrets returns what the masker recognizes in text.
//
// Overlaps are resolved by taking the match that starts earliest. That is what keeps the digit
// groups of an IBAN from also being read as a telephone number, and it holds whatever order the
// patterns happen to be tried in.
//
// Two matches that begin at the same byte would be decided by the order they were appended in
// (email, then IBAN, then the two phone patterns), which is why the sort is stable. No input is
// known that produces one: an address and an account number begin with different characters, and
// where one pattern's match would begin where another's does, the boundary rule has already
// refused it.
func findSecrets(text string) textScan {
	var found []span
	// An address is not boundary checked, because the contexts it hides in end in exactly the
	// characters a boundary check would refuse: the slash of a URL path and the angle bracket of a
	// display name. Its own character classes already keep it from starting inside a word, since
	// the local part is greedy leftwards.
	found = appendMatches(found, text, emailRe, kindEmail, nil, false)
	found = appendMatches(found, text, ibanRe, kindIBAN, validIBAN, true)
	found = appendInternationalPhones(found, text)
	found = appendMatches(found, text, nationalPhoneRe, kindPhone, validPhone, true)
	sort.SliceStable(found, func(i, j int) bool { return found[i].start < found[j].start })
	kept := make([]span, 0, len(found))
	end := 0
	for _, s := range found {
		if s.start < end {
			continue // overlaps something already kept, which started earlier or is longer
		}
		kept = append(kept, s)
		end = s.end
	}
	return textScan{text: text, spans: kept}
}

// appendMatches adds the matches of re that pass every test in the loop below. Two of those tests
// are the caller's: ok, which decides on the matched value, and bounded, which requires the match
// to stand on its own.
func appendMatches(dst []span, text string, re *regexp.Regexp, kind secretKind, ok func(string) bool, bounded bool) []span {
	return appendMatchesIn(dst, text, 0, len(text), re, kind, ok, bounded)
}

// appendMatchesIn is appendMatches over text[from:to] alone. The offsets it records, and the
// boundary it checks, are the whole text's, so a match is judged by what is really either side of
// it and not by where the region happens to end.
func appendMatchesIn(dst []span, text string, from, to int, re *regexp.Regexp, kind secretKind, ok func(string) bool, bounded bool) []span {
	for _, m := range re.FindAllStringIndex(text[from:to], -1) {
		start, end := from+m[0], from+m[1]
		v := text[start:end]
		// A value longer than the redaction map can store is not one of the three things the
		// masker knows, and taking it would leave a value apply has no token for.
		if len(v) > maxSecretBytes {
			continue
		}
		if bounded && !boundedBy(text, start, end) {
			continue
		}
		if ok != nil && !ok(v) {
			continue
		}
		dst = append(dst, span{start: start, end: end, secret: foundSecret{Kind: kind, Value: v}})
	}
	return dst
}

// appendInternationalPhones adds the international numbers in text. A run that stands on its own
// and holds 8 to 15 digits is one number, whole. A run that holds more is not one number, and
// nothing in it says where a number would end, so it is refused whole: ADR 12 section 5 refuses to
// guess, and a miss is recoverable where an over-reach is not ("+4111 1111 1111 1111",
// "+62 812 3456 7890 12345"). The one exception is a run that is a number followed by a second
// number the national rule accepts on its own terms ("+62 812-3456-7890 0812-3456-7890",
// "+1 555 010 1234 (555) 010-1234"). The second number is the evidence, so such a run is cut
// before it (phoneCut), and the rest of the run is read by the national pattern as text with no
// plus in front. A run refused for anything else (too few digits, glued to a word) is not cut,
// and the national scan in findSecrets still reads it.
func appendInternationalPhones(dst []span, text string) []span {
	for _, m := range internationalPhoneRe.FindAllStringIndex(text, -1) {
		start, end := m[0], m[1]
		if !boundedBy(text, start, end) {
			continue
		}
		v := text[start:end]
		if len(v) <= maxSecretBytes && validPhone(v) {
			dst = append(dst, span{start: start, end: end, secret: foundSecret{Kind: kindPhone, Value: v}})
			continue
		}
		cut := phoneCut(text, start, end)
		if cut < 0 {
			continue
		}
		dst = append(dst, span{start: start, end: cut, secret: foundSecret{Kind: kindPhone, Value: text[start:cut]}})
		// The rest is judged by the whole national rule, validPhone and the boundary included. The
		// number that justified the cut passes it; anything after that number in the run passes
		// only if it is a national number too, so an address, a release or a total after it stays
		// as written ("+44 20 7946 0958 0812-3456-7890  192.168.100.200").
		dst = appendMatchesIn(dst, text, cut, end, nationalPhoneRe, kindPhone, validPhone, true)
	}
	return dst
}

// phoneCut returns where to cut the international run at [start,end), which holds more than
// fifteen digits, or -1 when it must not be cut. A cut is the end of a group, before a separator,
// where three things hold: the part before it stands on its own (boundedBy), it holds 8 to 15
// digits (validPhone), and what follows it in the run begins with a number the national rule
// accepts (nationalNumberAt). The earliest such cut is taken, because the number found after it
// is whole, and any later cut would put part or all of that number into the international token
// ("+1 555 010 1234 (555) 010-1234" is cut before the parenthesis, never after "(555").
//
// The first test is implied by the third: the part before can only fail to stand on its own here
// when a single "." or "-" and a digit follow it, and then the number after it is refused by the
// same boundary rule. It is kept so that the cut states the whole plus rule for what it masks.
//
// It reads at most fifteen digits of the run, and nationalNumberAt reads a bounded window after
// each candidate, so a run of any length costs a few hundred bytes here.
func phoneCut(text string, start, end int) int {
	digits := 0
	for i := start + 1; i < end; i++ {
		if !isDigit(text[i]) {
			continue
		}
		digits++
		if digits > 15 {
			return -1
		}
		if i+1 < end && !isDigit(text[i+1]) && boundedBy(text, start, i+1) && validPhone(text[start:i+1]) &&
			nationalNumberAt(text, i+1, end) {
			return i + 1
		}
	}
	return -1
}

// nationalWindow is how far past a cut nationalNumberAt reads: the separator run before the next
// group (at most two bytes) and the longest match nationalPhoneRe can make (21 bytes: an opening
// and a closing parenthesis, four groups of at most four digits and three separators). Every match
// that begins at that group fits inside it, so the first match in the window is the first match
// in the whole rest of the run whenever it begins there.
const nationalWindow = 2 + 21

// nationalNumberAt reports whether the run text[from:end], which begins at a separator, begins
// with a national number the national rule accepts on its own terms: the first match of
// nationalPhoneRe in it has nothing but separators before it, stands on its own in the whole text
// (boundedBy) and passes validPhone. A match that begins inside the next group, after a digit, is
// a piece of something else and does not count.
func nationalNumberAt(text string, from, end int) bool {
	window := text[from:min(end, from+nationalWindow)]
	m := nationalPhoneRe.FindStringIndex(window)
	if m == nil || strings.ContainsAny(window[:m[0]], "0123456789") {
		return false
	}
	s, e := from+m[0], from+m[1]
	return boundedBy(text, s, e) && validPhone(text[s:e])
}

// boundedBy reports whether the match at [start,end) stands on its own rather than in the middle
// of a longer token. Without it a pattern that matched a prefix would mask part of something else:
// three digits of a hash, the first labels of a hostname.
//
// It is a byte test and not a rune test on purpose: every character either side that could
// continue one of these three patterns is ASCII, and a multi-byte rune's bytes are all >= 0x80,
// which none of the sets below holds.
func boundedBy(text string, start, end int) bool {
	if start > 0 {
		switch c := text[start-1]; {
		case isAlnum(c), c == '/', c == '@', c == '_', c == '+', c == '.', c == '-':
			return false
		}
	}
	if end < len(text) {
		switch c := text[end]; {
		case isAlnum(c), c == '/', c == '@', c == '_':
			return false
		case (c == '.' || c == '-') && end+1 < len(text) && isDigit(text[end+1]):
			// A dotted quad or a longer dashed run that the pattern only matched the front of.
			return false
		}
	}
	return true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isAlnum(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// validPhone reports whether a match of either phone pattern is a telephone number. It is not the
// whole of the phone rule, and neither are the patterns: the patterns settle the shape, down to
// which separators count, and validPhone reads the leading plus and the digit groups.
// "555a010a1234" satisfies validPhone and is still never masked, because no pattern matches it.
//
// A leading plus is a country code, and a country code is what makes a run of grouped digits a
// telephone number rather than something else that is written the same way. So the international
// form needs nothing but E.164's own bounds: at most 15 digits, and at least eight, because
// nothing shorter is a number somebody could be called on.
//
// The national form has no country code, so it has to be told apart from the other things people
// write as groups of digits, and getting that wrong is expensive in one direction: an over-reach
// replaces somebody's text with a placeholder, the sink never sees the original and the value is
// written into redaction_map, which the migration calls personal data by construction. A miss only
// costs a number reaching the sink. So the national form is narrow on purpose:
//
//   - nine to fifteen digits, since eight grouped digits is a date as often as a number;
//   - EXACTLY THREE groups. Four groups is a dotted quad (192.168.100.200, 172.217.169.110) or a
//     build number, and nobody writes a national telephone number in four groups;
//   - AT LEAST ONE group of exactly four digits. Every national spelling has one (0812-3456-7890,
//     (555) 010-1234, 555.010.1234), and three groups of three digits is an address
//     (100.200.300), an invoice total (123.456.789) or a version;
//   - a FIRST GROUP THAT IS NOT A YEAR. 2024.100.200 and 2026-0921-1234 have the shape of a
//     number and read as a release and a reference; no national numbering plan starts an area
//     code with 19 or 20 and four digits.
//
// What this gives up is a real number whose first group happens to read as a year, which reaches
// the sink unmasked. ADR 12 takes that trade explicitly: the masker is a conservative baseline and
// what it misses is recoverable, while what it destroys is not.
func validPhone(s string) bool {
	groups := digitGroups(s)
	digits := 0
	for _, g := range groups {
		digits += len(g)
	}
	if strings.HasPrefix(s, "+") {
		return digits >= 8 && digits <= 15
	}
	if digits < 9 || digits > 15 {
		return false
	}
	if len(groups) != 3 {
		return false
	}
	if !slices.ContainsFunc(groups, func(g string) bool { return len(g) == 4 }) {
		return false
	}
	return !looksLikeAYear(groups[0])
}

// digitGroups is the runs of decimal digits in s, in order. Everything between them is a
// separator, which is the only thing the phone patterns put there.
func digitGroups(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if !isDigit(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		out = append(out, s[i:j])
		i = j
	}
	return out
}

// looksLikeAYear reports whether g is four digits that read as a year of this era (1900 to 2099).
// A date, a release and a reference number all begin with one; a national area code does not.
func looksLikeAYear(g string) bool {
	return len(g) == 4 && (strings.HasPrefix(g, "19") || strings.HasPrefix(g, "20"))
}

// validIBAN is the ISO 7064 mod-97 check, which is what makes the masker's IBAN rule conservative:
// a string of the right shape is masked only when its check digits are right, so an uppercase
// token that merely looks like an account number is left alone.
func validIBAN(s string) bool {
	compact := strings.ReplaceAll(s, " ", "")
	if len(compact) < 15 || len(compact) > 34 {
		return false
	}
	// The check runs over the string rotated by four: country code and check digits move to the
	// end, and every letter becomes two digits (A is 10). The remainder of that number modulo 97
	// is 1 for a well formed IBAN.
	rotated := compact[4:] + compact[:4]
	rem := 0
	for i := range len(rotated) {
		switch c := rotated[i]; {
		case isDigit(c):
			rem = (rem*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			rem = (rem*100 + int(c-'A') + 10) % 97
		default:
			return false
		}
	}
	return rem == 1
}

// secrets is every distinct value the scan found, in the order they first appear. The caller maps
// each one to a token and hands the map back to apply.
func (s textScan) secrets() []foundSecret {
	seen := make(map[foundSecret]struct{}, len(s.spans))
	out := make([]foundSecret, 0, len(s.spans))
	for _, sp := range s.spans {
		if _, dup := seen[sp.secret]; dup {
			continue
		}
		seen[sp.secret] = struct{}{}
		out = append(out, sp.secret)
	}
	return out
}

// apply returns the text with every value replaced by its token, refusing a result longer than
// maxChars characters (the record format's limit for the field).
//
// A missing token is an error and never a value left in place: a masker that silently passed
// something through would be worse than no masker, because the record would look masked.
func (s textScan) apply(field string, tokens map[foundSecret]string, maxChars int) (string, error) {
	if len(s.spans) == 0 {
		return s.text, nil
	}
	var b strings.Builder
	b.Grow(len(s.text))
	at := 0
	for _, sp := range s.spans {
		token, ok := tokens[sp.secret]
		if !ok || token == "" {
			return "", fmt.Errorf("pipeline: no redaction token for a %s in %s", sp.secret.Kind, field)
		}
		b.WriteString(s.text[at:sp.start])
		b.WriteString(token)
		at = sp.end
	}
	b.WriteString(s.text[at:])
	out := b.String()
	if utf8.RuneCountInString(out) > maxChars {
		return "", fmt.Errorf("%w: %s", ErrMaskedTooLong, field)
	}
	return out, nil
}

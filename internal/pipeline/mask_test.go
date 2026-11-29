package pipeline_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/pipeline"
	"github.com/gablooge/lawang/internal/record"
)

// The fixture set the backlog's second "Done when" line refers to: "masked text contains no email,
// phone or IBAN from the fixture set".
//
// It is written to be awkward rather than convenient. An address hides inside a URL and inside a
// display name, a number is written the three ways people write one, and an IBAN appears with and
// without its spaces. Every pattern also has cases that must NOT be masked, because a test that
// only proves that secrets disappear is passed by a masker that returns a constant.
var (
	maskedEmails = []string{
		"jane.doe@example.test", // plain
		"https://intranet.example.test/u/jane.doe@example.test?tab=1", // inside a URL
		"Jane Doe <jane.doe@example.test>",                            // inside a display name
		"jane+lawang@example.test",                                    // a plus tag
		"JANE@EXAMPLE.TEST",                                           // upper case
		"a@b.co",                                                      // the shortest shape that counts
	}
	keptEmails = []string{
		"@janedoe",             // a handle, with no local part
		"postmaster@localhost", // no dot in the domain
		"deploy@v2",            // no dot at all
		"jane@example.t",       // a one letter top level domain
	}
	maskedPhones = []string{
		"+62 812-3456-7890", // an international prefix and separators
		"+442079460958",     // an international prefix and nothing else
		"+1 (555) 010-1234", // an international prefix, parentheses and separators
		"0812-3456-7890",    // national, hyphens
		"(555) 010-1234",    // national, parentheses and a space
		"555.010.1234",      // national, dots

		// Issue #89: international numbers the first pattern split too early, so that its only
		// match ended on a digit and the boundary rule refused it.
		"+1555010123456",    // thirteen bare digits
		"+4930123456789",    // thirteen bare digits, another country code
		"+49 30 123456789",  // a group of nine digits
		"+43 1 234567890",   // Vienna: a one digit area code, then nine digits
		"+33 1 23 45 67 89", // Paris, as France writes it: a one digit group, then pairs

		// And the bare lengths that were already caught, which must stay caught.
		"+12345678",        // eight digits, the least E.164 allows here
		"+123456789012",    // twelve
		"+12345678901234",  // fourteen
		"+123456789012345", // fifteen, the most E.164 allows
	}
	keptPhones = []string{
		// Refused by the pattern, which needs a separator between groups and three digits in the
		// first group.
		"1752064245000",     // an epoch in milliseconds: digits, no separators
		"192.168.1.100",     // a dotted quad whose third octet is one digit
		"2026-09-21",        // a date: eight digits is not enough
		"1.0.0",             // a version
		"1752064245.000200", // a Slack timestamp
		"86a1xyz",           // a ClickUp task id

		// Refused by the digit count, which the pattern cannot express. Without these three the
		// rule would have no evidence outside its own unit test: every fixture above is already
		// refused a step earlier, so a masker that counted nothing would still pass.
		"+4420794",            // seven digits behind a country code
		"+4420794609581234",   // sixteen, one over what E.164 allows
		"1234 5678 9012 3456", // sixteen again, written as a person writes a number
		"+49 30 123",          // seven digits behind a country code, grouped
		"+49 30 123456789012", // sixteen, grouped, with a group longer than any the old pattern took

		// A plus in ordinary text. Since issue #89 the international pattern takes the whole run
		// of digits and separators after a plus, so each of these is what that run must not
		// swallow. A plus with no digit after it is not a number.
		"a+b", // arithmetic
		"C++", // a language
		// After the group behind the country code, a group is two digits or more, so a list of
		// single digits ends at its second and has too few digits to be a number.
		"+1 2 3 4 5 6 7 8",
		"+1.2.3",  // a version with a plus: the run ends at ".3" and holds two digits
		"+1.2.30", // the same with a two digit last group: three digits
		// A separator is at most two characters, so a longer run of them ends the number, and
		// the five digits before it are not one.
		"+62 812 ---- 3456 7890",
		// The edge of that rule: three separator characters already end the number. A real
		// number written with a spaced dash is missed on purpose (ADR 12 section 5): a longer
		// separator would let a plus reach across ordinary punctuation, and a miss is recoverable.
		"+62 812 - 3456 7890",
		"+62 812 - 3456 - 7890",
		// The single digit group is allowed only right after a country code of one to three
		// digits. A leading run of four is not a country code, so the run ends there with four
		// digits.
		"+1234 5 678901",
		// No country code begins with zero, so a plus and a zero is not one, however many digits
		// follow: bare, and grouped.
		"+08123456789012",
		"+0 12 34 56 78",
		"+08 1234 5678",
		// A national number right after a plus is not standing on its own, so the national rule
		// does not take it either (boundedBy refuses a plus on its left). Here the plus and the zero
		// are not a country code, and a doubled plus is not a number at all.
		"+0812-3456-7890",
		"C++12345678",
		// A comma and a colon are not separators: an amount, a short list, and a time.
		"+1,234,567.89",
		"+1234, 5678",
		"+12:30:45 1234",

		// IPv4 addresses, every one of which the pattern matches and validPhone refuses for having
		// four groups. These are the class the round 1 review found being replaced by a phone
		// token: for a connector whose first providers are a task tracker and a chat tool, "prod
		// is at 172.217.169.110" is ordinary content, and a masked address is gone from the sink
		// for good while the value sits in redaction_map.
		"192.168.100.200",      // every octet three digits
		"172.217.169.110",      // a public address, every octet three digits
		"198.051.100.042",      // zero-padded octets
		"192.168.100.200:8080", // an address and a port
		"10.0.0.1",             // the other end of the range, refused by the pattern

		// Three groups of three digits, which is not how anybody writes a telephone number and is
		// how people write plenty of other things.
		"100.200.300", // a commit or a build
		"123.456.789", // an invoice total written the Indonesian way

		// A first group that reads as a year: a date, a release, a reference.
		"2024.100.200",   // a version string
		"2026-0921-1234", // an order reference
		"1999-0102-0304", // the same shape in the other century

		// The classes the round 1 review asked for by name, which a pattern this shape has to be
		// held against: an order id, a version, a hash and a timestamp.
		"ORD-2026-0001-0042",   // an order id
		"v2026.100.200",        // a version with a prefix
		"e3b0c44298fc1c149afb", // a hash
		"2026-09-21T10:30:00Z", // a timestamp
		"1758448800.123456",    // a timestamp with microseconds
	}
	maskedIBANs = []string{
		"GB82 WEST 1234 5698 7654 32", // with spaces
		"GB82WEST12345698765432",      // without
		"NL91ABNA0417164300",
		"DE89 3704 0044 0532 0130 00",
	}
	keptIBANs = []string{
		// The same shape with the check digits changed. This is the case that proves the mod-97
		// check is doing the work: nothing about the string's shape says it is not an IBAN.
		"GB00WEST12345698765432",
		// An uppercase token of the right shape and the wrong checksum.
		"XX12ABCDEFGHIJKLMNOP",
	}
)

// tokensFor is a stand-in for the redaction map: a distinct, obviously artificial token per value.
// The database half is tested in TestTheRedactionMapKeepsOneTokenPerValue.
func tokensFor(scans ...pipeline.Scan) map[pipeline.Secret]string {
	out := map[pipeline.Secret]string{}
	for _, s := range scans {
		for _, sec := range s.Secrets() {
			if _, have := out[sec]; !have {
				out[sec] = fmt.Sprintf("[%s:TOKEN%d]", sec.Kind, len(out))
			}
		}
	}
	return out
}

func mask(t *testing.T, text string) string {
	t.Helper()
	scan := pipeline.Find(text)
	out, err := scan.Apply("text", tokensFor(scan), record.MaxText)
	if err != nil {
		t.Fatalf("Apply(%q): %v", text, err)
	}
	return out
}

// TestMaskedTextHoldsNoSecretFromTheFixtureSet is the backlog's second "Done when" line, one
// fixture at a time and then all of them in one text.
func TestMaskedTextHoldsNoSecretFromTheFixtureSet(t *testing.T) {
	t.Parallel()
	for _, group := range []struct {
		kind  pipeline.Kind
		texts []string
	}{
		{pipeline.KindEmail, maskedEmails},
		{pipeline.KindPhone, maskedPhones},
		{pipeline.KindIBAN, maskedIBANs},
	} {
		for _, text := range group.texts {
			got := mask(t, "before "+text+" after")
			if secret := theSecretIn(t, text, group.kind); strings.Contains(got, secret) {
				t.Errorf("masking %q left the %s in it: %q", text, group.kind, got)
			}
			if !strings.HasPrefix(got, "before ") || !strings.HasSuffix(got, " after") {
				t.Errorf("masking %q did not leave the text around it alone: %q", text, got)
			}
			if !strings.Contains(got, "["+string(group.kind)+":") {
				t.Errorf("masking %q put no %s token in: %q", text, group.kind, got)
			}
		}
	}

	// All of them in one text, which is the fixture set the "Done when" line names.
	var b strings.Builder
	for _, text := range concat(maskedEmails, maskedPhones, maskedIBANs) {
		fmt.Fprintf(&b, "line: %s\n", text)
	}
	got := mask(t, b.String())
	for _, text := range concat(maskedEmails, maskedPhones, maskedIBANs) {
		for _, kind := range []pipeline.Kind{pipeline.KindEmail, pipeline.KindPhone, pipeline.KindIBAN} {
			if s := secretIn(text, kind); s != "" && strings.Contains(got, s) {
				t.Errorf("the masked fixture set still holds the %s %q", kind, s)
			}
		}
	}
}

// TestTheMaskerLeavesWhatIsNotASecretAlone is the other half, and the half a masker that returns a
// constant fails. Every one of these is the shape of a secret and is not one.
func TestTheMaskerLeavesWhatIsNotASecretAlone(t *testing.T) {
	t.Parallel()
	for _, text := range concat(keptEmails, keptPhones, keptIBANs) {
		in := "before " + text + " after"
		if got := mask(t, in); got != in {
			t.Errorf("masking changed %q, which is not a secret, into %q", in, got)
		}
	}
}

// TestTheMaskerLeavesOrdinaryTextExactlyAsItIs. Without this a masker that replaced the whole
// string would pass every test above that only looks for what is gone.
func TestTheMaskerLeavesOrdinaryTextExactlyAsItIs(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"",
		"Ship the release on Friday.",
		"Deploy 3 replicas to eu-west-1 at 09:30, see runbook/deploy.md",
		"Harga: Rp 1.500 per unit",
		"ümläute und ein Emoji \U0001F600",
	} {
		if got := mask(t, text); got != text {
			t.Errorf("masking changed %q into %q", text, got)
		}
	}
}

// TestAnIBANSwallowsTheDigitsInsideIt. The digit groups of an IBAN are a telephone number to the
// phone pattern, so the two patterns overlap on purpose. The earlier match wins, which is why the
// overlap rule is by position and not by the order the patterns are tried in.
func TestAnIBANSwallowsTheDigitsInsideIt(t *testing.T) {
	t.Parallel()
	got := mask(t, "pay to GB82 WEST 1234 5698 7654 32 today")
	if strings.Contains(got, "phone") {
		t.Errorf("the digits of an IBAN were masked as a telephone number: %q", got)
	}
	if want := 1; strings.Count(got, "[iban:") != want {
		t.Errorf("got %q, want exactly %d iban token", got, want)
	}
}

// TestTheIBANRuleIsTheChecksumAndNotTheShape. The two strings differ in nothing but their check
// digits, so a masker that matched on shape alone would mask both and one that matched on nothing
// would mask neither. This is the pair that says the mod-97 check is what decides.
func TestTheIBANRuleIsTheChecksumAndNotTheShape(t *testing.T) {
	t.Parallel()
	const good, bad = "GB82WEST12345698765432", "GB00WEST12345698765432"
	if got := secretIn(good, pipeline.KindIBAN); got != good {
		t.Errorf("a valid IBAN was not recognized: got %q", got)
	}
	if got := secretIn(bad, pipeline.KindIBAN); got != "" {
		t.Errorf("an IBAN with the wrong check digits was masked as %q", got)
	}
}

// TestOneValueBecomesOneToken. The same address twice in one text is one secret and one token, so
// a reader of the record can still see that the two mentions are the same person.
func TestOneValueBecomesOneToken(t *testing.T) {
	t.Parallel()
	got := mask(t, "ask jane.doe@example.test, and copy jane.doe@example.test")
	tok := "[email:TOKEN0]"
	if n := strings.Count(got, tok); n != 2 {
		t.Errorf("got %q, want the same token twice", got)
	}
	if strings.Contains(got, "TOKEN1") {
		t.Errorf("one value got two tokens: %q", got)
	}
}

// TestTwoValuesNeverShareAToken, the other direction: two addresses must not collapse into one, or
// a record would say two people are one.
func TestTwoValuesNeverShareAToken(t *testing.T) {
	t.Parallel()
	got := mask(t, "jane.doe@example.test and john.roe@example.test")
	if !strings.Contains(got, "TOKEN0") || !strings.Contains(got, "TOKEN1") {
		t.Errorf("two addresses did not get two tokens: %q", got)
	}
}

// TestMaskingIsIdempotent. A token must not look like a secret to the masker, or a second pass
// would mask the masking.
func TestMaskingIsIdempotent(t *testing.T) {
	t.Parallel()
	once := mask(t, strings.Join(concat(maskedEmails, maskedPhones, maskedIBANs), " | "))
	if twice := mask(t, once); twice != once {
		t.Errorf("a second pass changed the masked text:\n once: %q\ntwice: %q", once, twice)
	}
}

// TestApplyRefusesAValueWithNoToken. Leaving a value in place because its token is missing would
// be the worst failure this package has: a record that looks masked and is not.
func TestApplyRefusesAValueWithNoToken(t *testing.T) {
	t.Parallel()
	scan := pipeline.Find("write to jane.doe@example.test")
	if _, err := scan.Apply("text", nil, record.MaxText); err == nil {
		t.Fatal("Apply with no tokens returned no error")
	}
	if _, err := scan.Apply("text", map[pipeline.Secret]string{
		{Kind: pipeline.KindEmail, Value: "jane.doe@example.test"}: "",
	}, record.MaxText); err == nil {
		t.Fatal("Apply with an empty token returned no error")
	}
}

// TestMaskingThatOutgrowsTheFieldIsRefused. A token is longer than a short address, so a title cut
// to exactly the limit can outgrow it here. Cutting it down again would lose somebody's content
// without saying so, and leaving it unmasked is the one thing this stage exists to prevent.
func TestMaskingThatOutgrowsTheFieldIsRefused(t *testing.T) {
	t.Parallel()
	const addr, tok = "a@b.co", "[email:TOKEN0]"
	// A title of exactly the limit, whose last word is an address: masking makes it eight
	// characters too long.
	tooLong := strings.Repeat("x", record.MaxTitle-len(addr)-1) + " " + addr
	scan := pipeline.Find(tooLong)
	if _, err := scan.Apply("title", tokensFor(scan), record.MaxTitle); err == nil {
		t.Fatalf("a title of %d characters after masking was accepted", record.MaxTitle+len(tok)-len(addr))
	}
	// The longest title that still fits once the token is in, which proves the bound is the
	// field's own and not an accident of the fixture.
	fits := strings.Repeat("x", record.MaxTitle-len(tok)-1) + " " + addr
	scan = pipeline.Find(fits)
	got, err := scan.Apply("title", tokensFor(scan), record.MaxTitle)
	if err != nil {
		t.Fatalf("a title that is exactly the limit after masking was refused: %v", err)
	}
	if len(got) != record.MaxTitle {
		t.Errorf("the masked title is %d characters, want exactly the limit %d", len(got), record.MaxTitle)
	}
}

// TestTheMaskerCountsCharactersAndNotBytes, because the record format's limits are in Unicode code
// points. A text of multi-byte characters that fits must not be refused for being long in bytes.
func TestTheMaskerCountsCharactersAndNotBytes(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("é", record.MaxTitle-len("[email:TOKEN0]")) + "a@b.co"
	scan := pipeline.Find(text)
	if _, err := scan.Apply("title", tokensFor(scan), record.MaxTitle); err != nil {
		t.Fatalf("a title of %d characters was refused: %v", record.MaxTitle, err)
	}
}

// TestAValueTooLongToMapIsNotMasked. The redaction map bounds what it stores, so the masker must
// not find something it could not store: that would be a value with no token, which Apply refuses,
// and a whole delivery dead-lettered by one absurd address.
func TestAValueTooLongToMapIsNotMasked(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 600) + "@example.test"
	if got := pipeline.Find(long).Secrets(); len(got) != 0 {
		t.Errorf("a %d byte address was taken as a secret: %v", len(long), got)
	}
}

// TestAnInternationalNumberIsMaskedWhole is issue #89 in the contexts it was reported in, with the
// exact output: the whole number is one token, and nothing either side of it is touched.
func TestAnInternationalNumberIsMaskedWhole(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want, why string }{
		{"+1555010123456", "[phone:TOKEN0]", "thirteen bare digits, alone"},
		{" +1555010123456 ", " [phone:TOKEN0] ", "between spaces"},
		{"x +1555010123456 y", "x [phone:TOKEN0] y", "between words"},
		{"call +1555010123456 now", "call [phone:TOKEN0] now", "in a sentence"},
		{"+4930123456789", "[phone:TOKEN0]", "thirteen bare digits, another country code"},
		{"+49 30 123456789", "[phone:TOKEN0]", "a group of nine digits"},
		{"+43 1 234567890", "[phone:TOKEN0]", "a one digit area code"},
		{"(+62 812 3456 7890)", "([phone:TOKEN0])", "in parentheses, which are not part of it"},

		// What follows the number and is not part of it stays.
		{"+15550101234 5 apples", "[phone:TOKEN0] 5 apples",
			"a single digit is a group only right after a country code that is set apart"},
		{"+62 812-3456-7890.", "[phone:TOKEN0].", "a full stop"},

		// A run the international pattern refuses whole does not hide a national number inside it:
		// the national pattern reads the text on its own. Here the plus is glued to a word, which
		// the boundary rule refuses, and the national number after it is masked on its own terms.
		{"x+1 555-010-1234", "x+1 [phone:TOKEN0]", "a refused international run, with a national number in it"},

		// A run of more than fifteen digits is cut after its longest leading part that stands on
		// its own and holds 8 to 15, and the rest is read without the plus. Refused whole, each
		// of these leaked both numbers.
		{"+62 812-3456-7890 0812-3456-7890", "[phone:TOKEN0] [phone:TOKEN1]", "two numbers behind one space"},
		{"+1 555 010 1234 0812-3456-7890", "[phone:TOKEN0] [phone:TOKEN1]",
			"two numbers, and the cut is not after 0812, where a dash follows"},
		{"+62 812 3456 7890 12345", "[phone:TOKEN0] 12345", "a number and a group that is not one"},
		{"+49 30 123456789012", "+49 30 123456789012", "no part of sixteen digits stands alone with eight"},
		{"+62 812 3456 7890(0812) 3456-7890", "[phone:TOKEN0](0812) 3456-7890",
			"the rest is judged by what is really on its left, and a digit is glued to it"},

		// What a run that takes every group costs, pinned so that it stays a decision (ADR 12
		// section 5). A group of digits after a number is taken with it while the whole holds
		// fifteen digits or fewer, so the postcode goes with the phone and is stored with it.
		{"+49 30 123456 10115 Berlin", "[phone:TOKEN0] Berlin", "a postcode after a number, taken with it"},
		{"+62 812 3456 7890 12 apples", "[phone:TOKEN0] apples", "a count after a number, taken with it"},
		{"+1234 5678 9012 3456", "[phone:TOKEN0] 3456", "a card number after a plus is cut like a phone"},
		// Each of these is ordinary text after a plus with 8 to 15 digits in it, and the plus is
		// enough: an epoch in milliseconds, dotted runs, single digit lists ending in pairs, a date.
		{"+1732881234567", "[phone:TOKEN0]", "an epoch in milliseconds"},
		{"offset +1732881234567,", "offset [phone:TOKEN0],", "the same, in a sentence"},
		{"+2.0.20261129", "[phone:TOKEN0]", "a version with a date in it"},
		{"+1.2.34.56.78", "[phone:TOKEN0]", "a dotted run after a one digit country code"},
		{"+1 2 34 56 78", "[phone:TOKEN0]", "a spaced run after a one digit country code"},
		{"+20 1 2026-11-29", "[phone:TOKEN0]", "a date after a plus and a one digit group"},
		{"+1343373328 58855", "[phone:TOKEN0]", "two runs of digits behind one space"},
		{"+2026-11-29 12:30:45", "[phone:TOKEN0]:30:45", "a date and a time: the colon ends the run"},

		// The boundary rule, unchanged by #89: a number glued to a word is part of that word. This
		// is the shape Slack's unwrapping can produce from a labelled tel link
		// ("call<tel:+15550101234|+15550101234>now"), and it is the unwrapper's to avoid (B20).
		{"call+15550101234now", "call+15550101234now", "glued to words on both sides"},
	} {
		if got := mask(t, tc.in); got != tc.want {
			t.Errorf("mask(%q) = %q, want %q: %s", tc.in, got, tc.want, tc.why)
		}
	}
}

// spelling is a number written the way a person might, together with what the property needs to
// know about it: how many digits it holds, and every place it could be cut after a group.
type spelling struct {
	text   string
	digits int
	cuts   []spellingCut
}

// spellingCut is the end of a group that is not the last: the bytes and the digits before it, and
// whether the separator after it lets the part before it stand on its own. A single "." or "-"
// does not (a digit follows it, which is a dotted or dashed run cut short); a space, a
// parenthesis and any two character separator do.
type spellingCut struct {
	bytes, digits int
	standsAlone   bool
}

// group adds a group of digits behind sep, which is empty only before the first.
func (sp *spelling) group(sep, digits string) {
	if sp.text != "" {
		sp.cuts = append(sp.cuts, spellingCut{
			bytes:       len(sp.text),
			digits:      sp.digits,
			standsAlone: sep != "" && (len(sep) == 2 || strings.ContainsAny(sep[:1], " ()")),
		})
	}
	sp.text += sep + digits
	sp.digits += len(digits)
}

// international is the international number the masker must find in sp, by ADR 12 section 5: all
// of it when it holds 8 to 15 digits; when it holds more, its longest leading part that stands on
// its own and holds 8 to 15; and otherwise nothing.
func (sp spelling) international() string {
	switch {
	case sp.digits >= 8 && sp.digits <= 15:
		return sp.text
	case sp.digits > 15:
		want := ""
		for _, c := range sp.cuts {
			if c.standsAlone && c.digits >= 8 && c.digits <= 15 {
				want = sp.text[:c.bytes]
			}
		}
		return want
	}
	return ""
}

// e164Spelling writes a number of the given digit count the way a person might: a plus, a
// country code of one to three digits, then groups behind zero, one or two separator characters.
// The group right after the country code may be a single digit (Vienna, Paris); every group after
// it has two or more, which is the one shape rule the international pattern adds to E.164's
// count.
func e164Spelling(r *rand.Rand, digits int) spelling {
	seps := []string{"", " ", "-", ".", "(", ")", " (", ") ", "  ", "--", ". ", "-("}
	d := make([]byte, digits)
	for i := range d {
		d[i] = byte('0' + r.IntN(10))
	}
	d[0] = byte('1' + r.IntN(9)) // a country code never begins with zero
	cc := min(1+r.IntN(3), digits)
	sp := spelling{text: "+" + string(d[:cc]), digits: cc}
	rest := d[cc:]
	for least := 1; len(rest) > 0; least = 2 {
		n := min(least+r.IntN(6), len(rest))
		if len(rest)-n == 1 {
			n++ // a last group of one digit is not a group, so this one takes it
		}
		sp.group(seps[r.IntN(len(seps))], string(rest[:n]))
		rest = rest[n:]
	}
	return sp
}

// spellingContexts are the places a number is written in, each with nothing glued to it. The last
// two put a group of digits after it, behind one space, which is where the whole-run rule decides
// between taking the group with the number, cutting before it, and refusing both: a count, and a
// postcode.
var spellingContexts = []struct{ format, follow string }{
	{"%s", ""}, {" %s ", ""}, {"x %s y", ""}, {"call %s now", ""}, {"(%s)", ""}, {"%s, then", ""},
	{"tel: %s.", ""}, {"%s apples", "12"}, {"%s Berlin", "10115"},
}

// checkE164Spelling is the property itself: the international number found is the one
// spelling.international names, as one phone token, and the text around it is untouched. When the
// run holds fifteen digits or fewer it is the only phone; past that, what is left after the cut
// may hold a national number, which the national rule judges on its own and this does not.
func checkE164Spelling(t *testing.T, r *rand.Rand) {
	t.Helper()
	sp := e164Spelling(r, 1+r.IntN(20))
	number := sp.text
	ctx := spellingContexts[r.IntN(len(spellingContexts))]
	if ctx.follow != "" {
		sp.group(" ", ctx.follow)
	}
	text := fmt.Sprintf(ctx.format, sp.text)
	want := sp.international()
	var phones, international []string
	for _, sec := range pipeline.Find(text).Secrets() {
		if sec.Kind == pipeline.KindPhone {
			phones = append(phones, sec.Value)
			if strings.HasPrefix(sec.Value, "+") {
				international = append(international, sec.Value)
			}
		}
	}
	if want == "" {
		if len(international) != 0 {
			t.Fatalf("%d digits in %q (number %q): %q was taken as an international number", sp.digits, text, number, international)
		}
		return
	}
	if len(international) != 1 || international[0] != want {
		t.Fatalf("%d digits in %q (number %q): found %q, want exactly %q", sp.digits, text, number, international, want)
	}
	if sp.digits <= 15 && len(phones) != 1 {
		t.Fatalf("%d digits in %q: found %q, want only %q", sp.digits, text, phones, want)
	}
}

// TestEveryE164SpellingIsMaskedWhole is ADR 12 section 5's rule for a number with a country code,
// "nothing but E.164's bounds", as a property over spellings rather than a table of them. Issue
// #89 got past a table that had the twelve and the fourteen digit rows and not thirteen; a
// property does not choose which lengths and which group sizes to try.
func TestEveryE164SpellingIsMaskedWhole(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(89, 5))
	for range 20000 {
		checkE164Spelling(t, r)
	}
}

// FuzzE164Spelling is the same property, for the fuzzer to explore past the fixed seed.
func FuzzE164Spelling(f *testing.F) {
	for i := range uint64(8) {
		f.Add(i, i*0x9e3779b97f4a7c15)
	}
	f.Fuzz(func(t *testing.T, a, b uint64) {
		checkE164Spelling(t, rand.New(rand.NewPCG(a, b)))
	})
}

// theSecretIn is the exact substring the masker must have removed from a fixture, and it fails the
// test when the fixture does not carry one: a fixture that matches nothing would make the "no
// secret is left" assertion pass for the wrong reason.
func theSecretIn(t *testing.T, text string, kind pipeline.Kind) string {
	t.Helper()
	s := secretIn(text, kind)
	if s == "" {
		t.Fatalf("the fixture %q holds no %s at all, so it proves nothing", text, kind)
	}
	return s
}

func secretIn(text string, kind pipeline.Kind) string {
	for _, sec := range pipeline.Find(text).Secrets() {
		if sec.Kind == kind {
			return sec.Value
		}
	}
	return ""
}

func concat(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

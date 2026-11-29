# 12. The ledger, the supersede chain and the masker

Status: accepted, 2026-09-21 (backlog item B08)

## Decision

Step 5 of the drain path ([architecture 3.2](../architecture.md#32-drain-path-inside-worker)) is
`internal/pipeline`. [ADR 4](0004-record-format-v1.md) settled what a record is and left five
things to the stage that writes one; this record settles those five.

1. What "monotonic version" means, and what the chain is ordered by.
2. What the chain is keyed by, and what the ledger holds.
3. What happens to a record older than what an entity already has.
4. How the A, B, back to A case of ADR 4 decision 7 is detected, and what it costs.
5. What the masker recognizes, what a placeholder is, and where the map lives.

### 1. A version is ordered under the spelling its provider declares, or not at all

ADR 4 calls `version` opaque to a sink and, in the same paragraph, makes "monotonic per
`external_id`" a promise the provider's normalizer makes to the pipeline, "which B08 uses to keep
the supersede chain forward only". It never said what monotonic means for a string.

This record has now been wrong about that twice, in the same shape both times, and the shape is
worth naming before the decision: **it tried to read a property out of the strings themselves.**

- The first version said a version is ordered by **byte order**, because that is the only order an
  opaque string has. Round 1 showed the failure: with `"9"` and `"10"`, `"9" > "10"` byte-wise, so
  an older record arriving after a newer one was **not** stale. It superseded the newer record,
  became the head, and the sink's live version and the scope access is decided on both went
  backwards, with `Stale` at zero and no error anywhere.
- The second version added "two versions of **equal length** are ordered by their bytes, because
  every encoding whose byte order is its value order is fixed width". Round 2 showed that the
  converse does not hold and is what the rule actually needed: a fixed width encoding whose byte
  order is **not** its value order is also always the same length, so the refusal below never saw
  it. **Base64 is the concrete case.** Its alphabet is `A-Z a-z 0-9 + /`, so `z` is value 51 and
  `0` is value 52, while ASCII puts `z` at 122 and `0` at 48: a counter ticking from `...z` to
  `...0` sorts backwards. That is a Microsoft Graph `changeKey` and an Exchange ETag, which B13,
  B16 and B17 all depend on. A hash and a UUID have the same property. The reviewer drained the
  older `CQAAABYAAABz` after the newer `CQAAABYAAAB0` and watched the older one take the head and
  the newer one's scope, with nothing counted and no error: the round 1 failure again, in another
  encoding.

**So the pipeline stops inferring and the provider declares.** `provider.VersionOrder` is a
required method of `provider.Provider`, validated once at registration (`ErrNoVersionOrder`), and
its zero value is "no order", so a provider author who has not thought about this gets a start-up
refusal and never a silent guess. `compareVersions` in `internal/pipeline` then does exactly what
was declared and nothing else:

1. **`VersionOrderDecimal`**: both versions must be one run of decimal digits, ordered by the
   number they spell, whatever their length, with leading zeros counting for nothing. An unpadded
   counter and an epoch are this, and it is the commonest thing a real provider sends (ClickUp's
   `date_updated`, which B11 uses). **Proved, not promised:** a version that is not a digit run is
   refused.
2. **`VersionOrderLexical`**: both versions must be the same number of bytes, ordered by their
   bytes. A ULID, Crockford base32, uppercase hex, an epoch in milliseconds, an RFC 3339 timestamp
   in UTC with a fixed number of fractional digits. **This one is the provider's promise.** The
   fixed width is checked here and a change of width is refused; that the byte order is the value
   order is not checkable and never was, which is the whole point of the round 2 finding. It must
   not be declared for base64, for RFC 4648 base32 (whose alphabet runs `A-Z` then `2-7`, while
   ASCII runs `2-7` then `A-Z`), for a UUID, or for anything mixing letter cases.
3. **`VersionOrderBase64`**: both versions must decode as base64, under either RFC 4648 alphabet
   and padded or not, to the same number of bytes, ordered by those bytes. **The alphabet and the
   width are proved:** the pipeline decodes, so the alphabet's ASCII order cannot mislead it, and
   a decoded width that changed is refused. **What is still promised is the layout**, and it is
   the same promise lexical makes one level down: comparing decoded bytes is the value order only
   if the value is stored most significant first, which `provider.VersionOrder` states as
   "base64 of a fixed-width **big-endian** value". A program that has only the bytes cannot see
   whether they are big-endian, so a provider that declares base64 for a little-endian counter
   gets the unsafe direction for about half its pairs, exactly as a misdeclared lexical version
   does. The residual is in decision 3 beside the lexical one, and B16 and B17 are asked there to
   check the claim against two real values before they inherit it.

   The alphabet is **normalised and not detected**, which is a change from the first
   implementation. Detecting it per string refused pairs one provider had encoded one way: a
   URL-safe string containing neither `-` nor `_` is also valid standard base64, so it was read
   under one alphabet and its neighbour under another, and over 20,000 random pairs of 30 byte
   values (a real `changeKey`'s width) 40% were dead-lettered. The question was never a real one:
   the two alphabets differ in exactly two characters, every value is reachable in both, and a
   string spells the same bytes either way, so there is nothing to disambiguate and a fourth
   constant would make every provider author answer a question whose answers decode identically.
   What stays refused is a string holding characters from both alphabets at once, which no
   encoder emits, and anything that is not base64 at all. Padding is a spelling too, so `"AAA="`
   and `"AAA"` are one version.
4. **Anything the declaration cannot read is refused** (`ErrVersionNotComparable`, wrapping
   `ErrDeadLetter`, counted on `Prepared.VersionUnordered`). The head does not move, nothing is
   delivered, the error names the entity, both versions and the declared order, and the fix is on
   the normalizer.

**Where a provider author meets this** is `provider.Provider.Normalize` and `record.Record.Version`,
not this record. Both now say what the allowed spellings are and name the ordinary shapes that are
refused: a dotted version (`"1.9.3"` against `"1.10.2"`, a SharePoint file at `"9.0"` then
`"10.0"`), an RFC 3339 timestamp that grows a fractional second, and a raw base64 token declared as
lexical. Since a sink cannot see how a version is spelled (ADR 4 calls it opaque), a normalizer is
free to re-spell the provider's own token into something orderable, and that is the fix in each of
those cases.

Rejected on the way: **length then bytes** (it orders unpadded decimals correctly and inverts a
fixed-width base32 counter such as a ULID). **An optional declaration**, which is what round 1
rejected and what this is not: an optional interface leaves an unsafe default in place for the
provider that forgets, while a required method with a refusing zero value leaves nothing in place
at all.

**Two records of one entity that carry the same version are ordered by arrival.** That is the case
decision 7 is about, an entity that moved while the provider's version stood still, and the second
of the two supersedes the first.

**Arrival order is not a real order, and this is the one thing it decides.** The first version of
this record said the outbox makes it one, because "one entity's versions share an ordering key".
They do not: by [ADR 11](0011-hub-resolution.md) decision 3 the ordering key is
`{provider key}:{subscription id}`, so the outbox's FIFO
([ADR 10](0010-outbox-head-marker.md)) serializes one entity only while it arrives through one
subscription. One entity reached through two subscriptions of one tenant is two keys, and a
reconciliation pass beside the live feed is a third path; those drain concurrently. The residual is
in the Cost section.

The advisory lock is about the same paths and does not close that gap: it takes a transaction-scoped
lock on (tenant, provider, `external_id`) before the chain is read, which stops the chain being
**corrupted**, not the head being decided by whoever gets there second. Without it two transactions
can both read head X, and the second can demote what the first inserted, leaving two records
superseding X and one orphaned in the middle of the chain, with no constraint violated. The locks of
one delivery are taken in sorted order, so two deliveries carrying the same entities can queue but
cannot deadlock.

**Sorted by the lock key, which is the value that is locked** (changed in B10, issue #10). The
first version of this sorted the external ids and locked `hashtextextended` of them, which is a
64 bit hash, so a collision broke the order the sorting exists to create: with external ids
`A < B < C` and `hash(A) = hash(C)`, a delivery carrying `{A, B}` took the two locks in the
opposite order to one carrying `{B, C}`, and that is a deadlock and not a wait. At 64 bits it
would not have happened, and the retry ladder would have carried the aborted transaction if it
had, but the sentence "two entities whose keys collide only wait for each other" was not true
while the thing sorted and the thing locked were different values. The keys of a delivery are
now asked of Postgres in one statement and sorted as keys (`EntityLockKeys` and `lockOrder` in
`internal/pipeline`), which costs one round trip per delivery and makes the sentence true.

**The order between this lock and the outbox's.** Postgres has one advisory-lock namespace, a
64 bit key with no classid split, and two modules take locks in it: `internal/outbox` over
(tenant, ordering key), and this one over (tenant, provider, external id). The rule for any
transaction that ever holds both is one sentence: **take every advisory lock ascending by key**.
Nothing in the drain holds both today (B10's step 6 takes only entity locks and its step 7 only
the ordering key's), and the rule is written down here, and in a comment in both `queries.sql`
files, because the next thing that works an outbox row and a chain in one transaction (a
reconciliation pass, a repair, a batch finisher) would otherwise pick an order by accident.

**The namespace is split so that the rule needs no premise** (changed in B10 round 2, review of
pull request #56). The outbox ORs the high bit into its key and this module ANDs it out, so an
ordering-key value is always negative, an entity-key value is always non-negative, and the two
sets are disjoint by construction. Ascending order therefore puts every ordering-key lock before
every entity lock on its own, which is what the rule used to say in two clauses ("the
ordering-key lock first, then the entity locks").

The two clauses were a total order only while no ordering-key value ever equalled an
entity-key value, and nothing enforced that. With `K` an ordering key whose value equals entity
key `b`, a transaction holding `{K, a, b}` takes `K`, `a`, `b` while a `Prepare` holding
`{b, K}` takes `b`, `K`, and the two deadlock. That is a hash collision, so it would not have
happened, which is the same "at 64 bits it would not have happened" reasoning the decision
above exists to delete: a rule whose safety rests on an unstated and unenforced premise is not
a rule. (The two formulas cannot collide other than by hash: the outbox hashes
`tenant \x1f provider:subscription` and this hashes `tenant \x1f provider \x1f external_id`,
and a provider key admits neither `:` nor `\x1f`, so the strings always differ.)

The cost is one bit: each module has 63 bits instead of 64, so a collision within a module is
about twice as likely and is still a wait and not a deadlock. The alternative considered was
the two-argument `pg_advisory_xact_lock(int4, int4)` with a classid per module, which is
structural in the same way but cuts each key to 32 bits.

**That alternative was refused on cost, not on correctness**, and the distinction matters for
whoever reopens the question. Under "take every advisory lock ascending by key" a collision
inside a module is a wait in either design, so 32 bit keys would not bring the deadlock back.
What they would bring is false contention between unrelated entities: by the birthday bound,
any collision among 10,000 keys in a 32 bit space is already about a 1 percent chance, and at
100,000 keys about one colliding pair is expected, which is unrelated work serializing for no
reason. At 63 bits neither number is reachable. Each half is pinned by a test that reads
`pg_locks` inside the transaction that holds the lock, one per module, so neither formula can
quietly lose its bit.

### 2. The chain is per entity, and the ledger holds what was prepared

`record_ledger` has one row per record id, keyed `(tenant_id, record_id)`, and a partial unique
index makes exactly one row per `(tenant_id, provider, external_id)` the **head**. The chain is
therefore per entity and **never per scope**: a record that moves to another scope supersedes what
it was in the old one, so the sink replaces it rather than keeping a stale copy that the old
scope's members go on reading.

The provider is in the key although the external id already begins with it ("clickup:task:86a1xyz",
enforced by `record.Seal`). It adds no identity; it is what an operator filters a dead letter by.

**A row means prepared, never merely seen.** A record the stage skipped or held back is not
written, because a later legitimate arrival of that same version would then be skipped as already
delivered and the sink would never get it.

The external id is bounded at **2,048 bytes** in the ledger, which the record format does not bound
(it allows 1,024 characters, and 1,024 characters can be 4,096 bytes, while a btree tuple cannot
exceed about 2,700). A longer one cannot be linked into a chain at all, so `internal/pipeline`
refuses it by name (`ErrExternalIDTooLong`) rather than leaving a caller with "index row size
exceeds maximum". No provider mints one; if that ever changes, the format's own limit should become
a byte limit in a v2.

### 3. An older version is held back, not delivered and not linked

A record that is new to the ledger and older than the entity's head is **skipped and counted**
(`Prepared.Stale`). It is not linked, because links point forward only, and it is not delivered
unlinked, because a sink would then hold two live versions of one entity with nothing saying which
is current.

The commonest cause is a replayed dead letter, which architecture 3.2 sends to the back of the
queue on purpose and calls "a late arrival of an old version". The alternative, letting it take the
head, would supersede a newer record at the sink and with it the scope that access is decided on,
which is the failure this whole item exists to prevent.

**The residual risk, stated plainly, in both directions.** Two earlier versions of this record
understated it, and each understatement cost a round of review: the first stated only the safe
direction, and the second declared the unsafe one closed when it was closed only for encodings
whose out-of-order pairs differ in length. Under decision 1 the three directions are:

- **A delivery refused.** A version that does not fit the spelling its provider declared loses the
  delivery to `ErrVersionNotComparable` rather than having it guessed at. This is where a dotted
  version, a timestamp that grew a fraction, and a base64 token declared as lexical all land. It
  is loud, it is per delivery, and it is the safe direction: the head does not move.
- **A newer record held back.** A provider that declares `VersionOrderLexical` and whose
  same-width versions are not in byte order has the wrong record called stale. The symptom is a
  `Stale` count that is not zero while the sink stays behind. Nothing wrong is delivered and no
  access is widened, which is also the safe direction.
- **An older record taking the head and its scope**, which is the unsafe one. It has two sources,
  and they are the same mistake at two levels:
  - A provider that declares `VersionOrderLexical` while its versions are not in byte order. The
    inversion hits the pairs where the byte order and the value order disagree, which for a
    misdeclared encoding is about half of them.
  - A provider that declares `VersionOrderBase64` for a payload whose varying field is **not most
    significant first**. Decoding proves the alphabet and the width, and neither of those is the
    layout. A little-endian counter decodes perfectly and compares backwards at every carry, so
    the same half of its pairs invert. This one is worth naming for B16 and B17 in particular. A
    Graph `changeKey` is widely reported to decode to a structure of the shape
    `0f000000 16000000 <16 byte GUID> 0000 1d1a6140`, whose two leading DWORDs would then be
    little-endian, making the format **not uniformly big-endian**; the trailing change number
    would be the big-endian part and the GUID would be constant per item, which together would
    make a byte comparison right. **Nothing in this branch evidences any of that, the layout
    included.** No real `changeKey` has been examined here, because this branch holds no
    credential, and the only instance of that shape in it is a fixture this branch wrote, which
    cannot be the evidence for the layout it was written from. **B16 and B17 verify it against
    two real `changeKey` values of one item before declaring `VersionOrderBase64`**, and re-spell
    the version in the normalizer if it does not hold. Inheriting the claim from this record is
    not verification.

  **Nothing in this program can close either**, because "these bytes sort the way this value
  sorts" is not a fact about two strings: it is a fact about the encoding and the layout behind
  them, which is why decision 1 makes a provider state it once instead of letting the pipeline
  infer it every time. What is closed is the class that hurt twice here, since `VersionOrderUnset`
  refuses, `VersionOrderDecimal` is proved outright, `VersionOrderBase64` proves its alphabet and
  its width, and `VersionOrderLexical` refuses a width that changed. What is left in both cases is
  a provider author declaring something untrue about their own encoding, on a contract whose doc
  comment names, by name, what would make it untrue.

### 4. A, B, and back to A: dead-lettered and counted, as ADR 4 requires

ADR 4 decision 7 states the rule and marks it *decided by default, the maintainer may overrule*.
It is implemented here as written. An incoming record whose id is already in the ledger, that is
not its entity's head, and whose scope differs from the head's scope is **dead-lettered with a
reason of its own** (`ErrScopeReturned`, wrapping `ErrDeadLetter`) **and counted**
(`Prepared.ScopeReturned`), never skipped and never delivered. The error names the tenant, the
provider, the entity, the incoming scope and the head's scope, which is what an operator needs to
look the entity up at the source; ADR 4 says what they do then.

**The count is on `Prepared` and it survives the error.** ADR 4 asks for both because they answer
different questions: the dead letter tells an operator about one delivery, and the count tells them
whether this is happening at all. So `Prepare` returns the counters it had reached beside every
error it returns, with `Records` set to nil (the caller rolls the transaction back, so nothing it
decided may reach a sink). Returning a zero `Prepared` beside an error, which is what the first
implementation did, threw away not only this count but everything the delivery had already decided
about its other records. B25 adds `ScopeReturned` to a Prometheus counter; until B25 exists the
caller logs `Prepared`, which is one struct for the whole delivery.

Three things follow that are worth writing down because they are what the tests pin:

- **The rule also catches A, B, C, B**, since it compares against the head and not against the
  scope two steps back.
- **Retention turns it into an ordinary supersede.** B25 prunes ledger rows that are **not** their
  entity's head. Once the first record of the A, B, A story is pruned, the third record is simply
  one nobody has seen: it supersedes the head and becomes the head, which is right. So retention
  may prune non-heads freely and **may never prune a head**.
- **The second condition is equivalent to the third** and is written out anyway. When the incoming
  record is its entity's head, the head row is this row, so the scopes are equal and the third
  condition is false on its own. It stays so that the code can be read against this document line
  by line, and it is marked as equivalent at the line, because a mutation of it survives every test
  in the package and a reviewer should not have to rediscover why.

**A degraded record derives its scope through the same function the hydrated one uses.** That is a
rule on the provider, stated on `provider.Degrader`, not something the pipeline can check: it never
holds both paths' output for one record. Where the webhook body does not carry what the scope is
made of, `Degrade` returns `provider.ErrCannotDegrade` and the delivery waits for hydration or dies
on the ladder. **A guessed scope is never an option**: it would give one version of one entity two
ids, deliver it twice, and look like a move to this stage.

### 5. Masking: three patterns, a random placeholder, and a map that stays here

The masker is the conservative regex baseline of architecture section 7: an email address, a
telephone number and an IBAN, in `Title` and `Text` only.

- **Only title and text.** `author.display` is the provider's name for the author, which B23 will
  join a person to; masking it would empty the field for every provider that uses an address as a
  display name and would defeat its purpose.
- **Conservative means it refuses to guess.** An IBAN is masked only when its ISO 7064 mod-97 check
  digits are right, which is what keeps an uppercase token that merely looks like an account number
  out. Overlaps are resolved by position, so the digit groups inside an IBAN are not also read as a
  telephone number.
- **The telephone rule is asymmetric on purpose, because its two failures cost different things.**
  A miss lets a number reach the sink, which is recoverable. An over-reach replaces content with a
  placeholder, and that is not: the sink never sees the original and the value is written into
  `redaction_map`. A number with a country code needs nothing but E.164's bounds, because the `+`
  is what says it is a number. Without one, the rule is narrow: nine to fifteen digits, **exactly
  three groups** (four is an IPv4 address or a build number), **at least one group of four digits**
  (three groups of three is an address, an invoice total or a version), and a **first group that
  does not read as a year** (a date, a release, an order reference). What that gives up is a real
  number whose first group is 19xx or 20xx. The first implementation had only the digit count, and
  turned most IPv4 addresses (`192.168.100.200`, `172.217.169.110`) into telephone placeholders,
  which for a connector whose first providers are a task tracker and a chat tool is ordinary
  content destroyed. **The class the year rule gives up, named rather than left to be
  rediscovered:** a national service number whose first group is 19xx or 20xx. Australian premium
  rate numbers and Vietnamese hotlines are both spelled `1900 XXX XXX`, so `1900 654 321` is not
  masked, while `1800 123 456` and `1300 655 506`, one range over, are. The leading trunk zero is
  what saves nearly every other national plan (`0812-3456-7890`, `020 7946 0958`), which is why
  the class is this narrow.
- **What "the `+` is enough" reads, since #89.** The international pattern takes the whole run of
  digits and separators after the plus, and the bounds judge all of it, never a piece the pattern
  happened to stop at. Three shape rules keep ordinary text out of that run: **a separator is at
  most two characters** (a closing parenthesis and a space is the longest a number needs), **a
  group is two digits or more**, except the one right after a country code of one to three
  digits, which may be one (Vienna's `+43 1 234567890`, Paris's `+33 1 23 45 67 89`), and **no
  country code begins with zero**. A run of **more than fifteen digits** is not one number, and
  nothing in it says where a number would end, so it is **refused whole: a miss on purpose**,
  because this rule refuses to guess (`+4111 1111 1111 1111`, `+62 812 3456 7890 12345`,
  `+2026 11 29 12 30 45 00`, `+44 20 7946 0958 192.168.100.200` all stay as written). The one
  exception is evidence of a second number: **the run is cut only before a number the national
  rule accepts on its own terms**, at the end of a group where the part before it stands on its
  own and holds 8 to 15 digits, at the earliest such place, so that the second number is whole.
  The part before is masked under this rule and the rest of the run is read by the national rule
  alone, so an address, a release or a total after the second number stays as written
  (`+62 812-3456-7890 0812-3456-7890` and `+1 555 010 1234 (555) 010-1234` are two numbers, and
  `+44 20 7946 0958 0812-3456-7890  192.168.100.200` keeps its address). What the cut inherits
  is the national rule's own over-reach: a list of three four digit ids is a number to it, so
  `ids +1001 1002 1003 1004 1005` is cut and masked as two. And **a national number inside a
  refused plus run is judged on its own terms**, by the national rule, never by the plus
  (`x+1 555-010-1234` masks `555-010-1234`); one right after a plus does not stand on its own and
  is not taken (`+0812-3456-7890`). **What this costs, named like the year rule's class:** a
  group of digits after a number is taken with it while the whole holds fifteen digits or fewer,
  so `+49 30 123456 10115 Berlin` loses its postcode with the phone, and the postcode is stored in
  `redaction_map`. Telling a postcode from a last phone group is not something a pattern can do,
  and before #89 the same text leaked the phone instead. Ordinary text after a plus is masked too
  when the whole run holds 8 to 15 digits: an epoch in milliseconds (`+1732881234567`), dotted
  and spaced runs after a one digit country code (`+2.0.20261129`, `+1.2.34.56.78`,
  `+1 2 34 56 78`), a date (`+20 1 2026-11-29`), and two runs behind one space
  (`+1343373328 58855`). **Missed on purpose:** a run of more than fifteen digits with no
  national number in it, as above, and a number written with a spaced dash
  (`+62 812 - 3456 - 7890`), because a three character separator would let a plus reach across
  ordinary punctuation, and a miss is recoverable.
- **One delivery may map at most `MaxSecretsPerDelivery` (1,024) distinct values.** Everything the
  masker finds becomes a permanent row, in one statement, and the text it scans comes from a
  sender: `ingress.DefaultMaxBody` and `record.MaxText` are both 1 MiB, which is tens of thousands
  of distinct addresses if somebody wants it to be (a measured 500 KB of addresses produced 20,445
  rows in one statement). Without a bound, one delivery decides how large that statement is and how
  many rows of personal data this deployment keeps forever. Crossing it is a refusal by name
  (`ErrTooManySecrets`, wrapping `ErrDeadLetter`), the way an over-long external id is, and the fix
  is on the normalizer, which decides how much of a payload becomes one record. 1,024 is far above
  content and far below abuse; retention of what is under it stays B25's.
- **The placeholder is a random ULID, not a hash of the value.** A deterministic token would hand
  every sink an oracle: anyone with a guess at an address could compute its token and confirm that
  the address appears in that tenant's records, which is exactly the fact masking withholds.
  Salting does not close it, because a sink holds every salt there is: the tenant is its own, the
  kind is in the token's prefix, and the record id and `meta.delivery` are both on the record. So
  the property is that **the token's 80 random bits are not a function of ANY of them**, and
  `TestMintingOneValueTwiceGivesTwoTokens` pins exactly that: it drains one delivery, deletes the
  `redaction_map` and `record_ledger` rows as the superuser, and drains the same delivery again, so
  the second minting differs from the first in nothing a sink can see.

  The property names the 80 bits and not the token because the token is wider than the guarantee.
  A ULID is 48 bits of millisecond clock and 80 of entropy, and the two drains are two round trips
  apart, so their clocks differ whatever the entropy is derived from. Three versions of this test
  compared whole token strings and all three survived a digest: the third kept the real clock and
  drew only the entropy from `sha256(tenant, kind, value)`, which makes the last 16 characters of
  every token a complete offline oracle while the two strings still differ. The assertion is
  therefore on `Entropy()`, which is exactly the bits the sentence names. One value keeps one token
  within one tenant, so the same person reads as the same placeholder everywhere, and the same
  value in two tenants is two tokens.

  **The behavioural test cannot close this family on its own, so the mint is closed structurally
  as well.** A fourth scheme survived the corrected assertion: keep the real clock and draw the 80
  bits from `sha256(kind, value, that same millisecond)`. Two mintings of one value then really do
  differ, because the millisecond does, and the sink can still compute the token from a guess,
  because the millisecond is the first 10 characters of the token it was handed. No comparison of
  two mintings can tell that apart from `crypto/rand`. What every one of the four schemes needs is
  the value, so the fix is that the value cannot get there, and that takes two rules rather than
  one. **The mint is closed:** `token` takes a `secretKind` and nothing else, its body names
  nothing it did not declare beyond `fmt.Errorf` and `ids.NewUnpredictable`, it must call that
  function and not merely name it, and `internal/pipeline` may name `internal/ids` exactly once,
  in that call. **The value is not named elsewhere:** a `foundSecret`'s `Value` may be named only
  at the two statements of `mapSecrets` that have to name it. The first rule alone guards a
  function name while the property is about the package, and the round 5 review proved the
  difference by putting the fourth scheme back as a second mint beside `token`, with no forbidden
  import, every rule satisfied and the offline oracle reproduced in full. Every spelling of that
  scheme the reviews have written names the field, and the second rule reports each of them.
  `TestTheMaskingMintCannotSeeTheValue` fails on a wider signature, on a parameter that is not the
  kind, on a call site that converts a value into one, on a package-level or helper name reaching
  into the body, on an import that can digest a value or mint a ULID (`crypto/*`, `hash/*`,
  `math/rand`, `oklog/ulid`, `blake3`), on a `go:linkname`, on a mint that stops calling
  `ids.NewUnpredictable`, and on a read of a `.Value` at a statement that is not on the
  allow-list. It is modelled on `TestRecordIDHasNoCallerOutsideRecord` and carries the same
  caveat: a scan reads source text, so it is a tripwire that tells an honest change at once, by
  name, and not a guard against text arranged to hide from it. **It narrows the family, it does
  not close it**, and the Cost section says what that means. The behavioural tests stay, because
  they cover what a scan cannot see, that the bits a real run produces differ.
- **Its 80 random bits come from `crypto/rand`** (`ids.NewUnpredictable`), not from `ids.New`,
  whose own doc comment forbids that use: `New` draws them from `math/rand` seeded once at process
  start, through a MONOTONIC reader, so two ids minted in one millisecond differ by an increment of
  at most 2^32 and one observed id narrows what follows it to a searchable window. A placeholder is
  not a capability, so neither is a disclosure on its own. What they would cost is that a
  placeholder planted in source text could be made to collide with a real mapping an operator later
  resolves, and that the gap between two tokens would say how many values this deployment masked in
  between, across tenants. Both are cheap to avoid, so they are avoided, and
  `TestTwoTokensMintedTogetherAreNotOneStepApart` is what would notice the call going back.
- **The map stays here.** `redaction_map` is row-level secured per tenant, no helper role is
  granted anything on it, and nothing sends it anywhere. It holds personal data by construction and
  an operator prunes it by `last_seen_at` (B25). Both of its policies, and every other policy in
  the schema, are pinned by predicate in `TestEveryPolicySaysWhatTheDesignSaysItSays` and by
  behaviour in `TestAnotherTenantsLedgerAndRedactionMapAreInvisible`: counting policies, which is
  all the schema test used to do, is passed by a policy that isolates nothing. There is no
  `first_seen_at` column, because nothing would read one and the token's own ULID prefix is
  already the millisecond the mapping was minted.
- **Masking is the last stage**, after the ledger has decided, so a record that is skipped or held
  back costs no work and leaves no trace in the map.
- **A field that masking makes too long is a dead letter** (`ErrMaskedTooLong`). A placeholder is
  34 characters and replaces something between 6 and 21, so this is not only "a title cut to
  exactly the format's limit": any field that is more than roughly 62% short secrets by length
  outgrows the limit whatever its size, and the whole class dies here. Cutting it down again would
  lose somebody's content silently and leaving it unmasked is the one thing this stage must never
  do, so the delivery dies and the fix is on the normalizer. Realistic content is nowhere near
  that ratio.
- **A masking failure the database caused is NOT a dead letter.** `ErrMaskedTooLong` and
  `ErrTooManySecrets` are about the record, and the same bytes give the same answer on every
  attempt. A cancelled context, a lost connection or a refused write inside the redaction upsert is
  about this deployment, and classifying one of those as a dead letter would destroy a delivery the
  retry ladder would have carried. `Prepare` tests for the two by name and lets everything else
  walk the ladder.

## Why

- The two halves of the stage are separate calls (`Normalize`, then `Prepare` inside the caller's
  transaction) because one of them talks to a provider's API and the other holds a transaction, and
  architecture section 10 forbids doing both at once. It also lets the worker commit the ledger
  rows together with whatever else it stores for the row it is draining, which is step 6.
- Everything the stage refuses is classified once, as `ErrDeadLetter` or not, so the caller has one
  question to ask. A provider's API that is down, or a database that is not answering, is not a
  dead letter. A record the format refuses, a tenant that does not match the seal, an entity that
  moved back, an external id that cannot be keyed: those are, because the same bytes produce the
  same answer on every attempt.
- `record.SealedFor` is asked here and nowhere else. The tenant is in no field of the envelope, so
  a record sealed for tenant A marshals identically under tenant B and no sink can tell. This is
  the one place that can, and a false there is a bug or an attack, never a retry.

## Cost

- **The version order covers three spellings and refuses the rest.** A normalizer whose versions
  fit none of them loses every second delivery of an entity to `ErrVersionNotComparable`, which is
  loud and costs a dead letter per change. That is the price of not guessing, and it is deliberate:
  the alternative is the failure round 1 found and the one round 2 found. **Two declarations can be
  untrue without the program being able to tell**, and both get the residual of decision 3's third
  bullet, which this record does not claim to close: `VersionOrderLexical` for versions that are
  the same width but not in byte order, and `VersionOrderBase64` for a payload that decodes
  cleanly but is not most significant first. Every provider from B11 on has to know all of this,
  and the normalizer contract now says so: it is written on `provider.Provider.Normalize` and on
  `record.Record.Version`, which is what a provider author reads, and `provider.VersionOrder`
  names the encodings that break the lexical promise and the layout that breaks the base64 one.
- **The masking tripwire narrows the derived-placeholder family, it does not close it.** The two
  rules of decision 5 refuse every spelling in which the four schemes were actually written. They
  do not make a derived placeholder unwritable. The second rule reports a `.Value` selector, which
  is a name and not the value: a `foundSecret` handed whole to another function takes the value
  with it, and `fmt.Sprint` renders it without naming the field, as does `reflect`. The allow-list
  keys on rendered statement text as well, so an allowed entry can be spoofed by a different
  statement that renders identically to it. An author inside `internal/pipeline` can therefore
  still write a derived placeholder in several ways. **This record does not enumerate them,
  deliberately.** Two enumerations were written here and both went stale within a round, and a
  list of escape routes invites the next reader to believe it is complete. What the tripwire buys
  is that writing a derived placeholder has to be deliberate. Closing it properly means following
  the value rather than naming its readers, which is a dataflow pass over the package and a larger
  thing than this record decided to buy. B11 onward should read the caveat at the top of
  `internal/pipeline/mint_tripwire_test.go`, which says the same thing beside the rules.
- **A required method on `provider.Provider` is a cost of its own.** Every provider must implement
  `VersionOrder`, including one whose versions never need ordering, and the registry refuses it at
  start-up if it does not. That is the point (an optional declaration leaves an unsafe default in
  place for the provider that forgets), and the price is a method on an interface that already has
  three.
- **Two subscriptions of one tenant onto one entity have no order at all.** The ordering key is
  `{provider key}:{subscription id}` (ADR 11 decision 3), so the outbox's FIFO does not serialize
  one entity across two subscriptions, and a reconciliation pass beside the live feed is a third
  path. With DIFFERENT versions the rules of decision 1 still decide, so this costs nothing. With
  EQUAL versions there is nothing left but arrival, and whichever transaction takes the advisory
  lock second becomes the head and its scope is what access is decided on, whichever one is
  actually current at the source. The lock prevents a corrupted chain; it does not create an
  order. `TestTwoWritersOfOneEntityLeaveOneChain` races six equal-version moves and asserts that
  the result is one chain, deliberately not which head. Closing it needs a tiebreaker the pipeline
  can check: `occurred_at` is on every record and is already validated, and it belongs to the item
  that ships deletes, where the same question comes back.
- **The A, B, A window stays open until an operator acts.** That is ADR 4's decision, not a new
  one: the dead letter and the counter are what make it visible, and the record stays at the sink
  in the scope the entity has left until the dead letter is dealt with.
- **The entity advisory lock is one statement per entity per delivery, plus one for the whole
  delivery** (the statement that asks for the keys, since B10), and it makes a second delivery
  of one entity wait rather than fail. It is cheap and it is not free.
- **The external id's byte bound is stricter than the format's**, so a record the format allows can
  be refused here. Nothing a provider mints comes near it, and the refusal is by name.
- **A degraded record's scope is a contract and not an enforcement.** The pipeline cannot compare a
  scope it only ever sees once. A provider that derives it twice, by two routes, breaks the rule
  and the symptom is a duplicate delivery that looks like a move. Every provider's tests have to
  hold the two paths to one id, as `internal/provider/fake` does.
- **The masker's patterns will both miss and over-reach.** It is a baseline, replaceable per
  architecture section 7, and its job is to be predictable rather than complete. What it misses
  reaches the sink; what it over-reaches costs a placeholder in somebody's text, and the original
  is gone from the sink for good. That asymmetry is why the telephone rule above gives up a real
  number whose first group reads as a year, and why the "must not match" fixtures carry an IPv4
  address, an order id, a version string, a hash and two timestamps: the over-reach is the failure
  worth testing for.
- **A delivery above the secret bound dies rather than being trimmed.** 1,024 distinct values is
  a number chosen against measurements, not derived from anything, and a provider that legitimately
  batches very large payloads into one record will meet it. The refusal is by name and the fix is
  on the normalizer, which is the same answer `ErrMaskedTooLong` gives.
- **The redaction map is a table of personal data**, in the same database as everything else. It is
  the price of being able to resolve a placeholder at all, and the alternative (no map) would make
  masking irreversible even for the deployment that did it.

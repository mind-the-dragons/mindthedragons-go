// The filters that decide what may leave the customer's server.
//
// They run on the customer's server and are the last thing a value passes before it is sent. The
// ingest service has the same filters, and so has the Hatchling for every other language. All of
// them are checked against the same lists of cases (testdata/cases), so they cannot drift apart.
// A change here must be made there too.

package mindthedragons

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The names of the inputs that the switches in the Mind the Dragons app add to a tool.
const (
	intentInput = "mindthedragons_intent"
	modelInput  = "mindthedragons_model"
	likeInput   = "mindthedragons_like"
)

// maxValue is the longest value that is sent, counted in characters.
const maxValue = 200

// maxLookedAt is the most characters of a value the filter looks at. A longer value is cut first.
const maxLookedAt = 500

// An input is private when its name contains one of these anywhere ("accessToken", "emailaddress"),
var privateParts = []string{
	"password", "passwd", "passphrase", "passcode", "pwd", "pswd", "secret", "token", "apikey", "credential", "cookie", "session",
	"email", "phone", "ssn", "socialsecurity", "cvv", "iban", "jwt", "bearer", "authoriz", "creditcard", "cardnumber", "birth",
	"mnemonic", "recovery", "passport", "taxid", "bankaccount", "accountnumber", "routingnumber", "verificationcode",
	"securitycode", "authcode", "accesscode", "backupcode", "resetcode", "username", "signature", "nonce", "certificate",
	"connectionstring", "databaseurl", "webhook",
}

// or when one of its words is one of these ("api_key", "auth"), or when it ends in "key".
var privateWords = map[string]bool{
	"pass": true, "pw": true, "key": true, "keys": true, "auth": true, "mail": true, "card": true, "pin": true, "otp": true, "dob": true, "seed": true, "login": true,
	"sid": true, "sig": true, "cc": true, "pan": true, "cert": true, "pem": true, "dsn": true,
}

var (
	camelEdge   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	notWordPart = regexp.MustCompile(`[^a-z0-9]+`)
	notNamePart = regexp.MustCompile(`[^a-z0-9]`)
	manySpaces  = regexp.MustCompile(` +`)

	// A name and password inside an address: "postgres://admin:hunter2@db".
	addressWithPassword = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^ /@:]+:[^ /@]+@`)
	// "Basic ..." or "Bearer ...", as sent in a sign-in header. The word after it decides.
	signInHeader = regexp.MustCompile(`(?i)\b(basic|bearer) +([^ ]+)`)
	// A text that says what a secret is: "password for admin is hunter2", "client_secret: abc123",
	// "api_key=abc123". A "_" before or after the word that names the secret counts as the end of a word.
	saysSecret = regexp.MustCompile(`(?i)(?:password|passwd|passphrase|passcode|pwd|secret|token|apikey|session[_ -]?id|sessid|(?:^|[^A-Za-z0-9])(?:pw|pass|key|sid))(?:[^A-Za-z0-9.!?][^.!?]{0,39}?)??(?:\bis\b|=|:) *([^ ]+)`)
	// The same without "is": "my password hunter2".
	secretThenWord = regexp.MustCompile(`(?i)(password|passwd|passphrase|passcode|pwd) +([^ ]+)`)
	// A one-time code: "otp 483920".
	oneTimeCode = regexp.MustCompile(`(?i)\b(otp|pin) *[:=]? *\d{4,8}\b`)
	// Well-known beginnings of keys.
	knownKey = regexp.MustCompile(`\b(sk|pk|rk)[-_][A-Za-z0-9_-]{16,}|\b(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|\bgithub_pat_[A-Za-z0-9_]{20,}|\bnpm_[A-Za-z0-9]{20,}|\bwhsec_[A-Za-z0-9+/=_-]{16,}|\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}|\bxox[abprs]-[A-Za-z0-9-]{10,}|\b(AKIA|ASIA)[A-Z0-9]{16}\b|\bAIza[0-9A-Za-z_-]{20,}|\bmtd_[A-Za-z0-9_-]{16,}`)
	// A signed token, or any key made of three long parts joined by dots.
	threeParts = regexp.MustCompile(`[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	// A code in groups of four to six capitals and digits joined by dashes, as recovery codes and licence keys are written.
	groupedCode = regexp.MustCompile(`^[A-Z0-9]{4,6}(-[A-Z0-9]{4,6}){2,}$`)
	emailInText = regexp.MustCompile(`(?i)[^ @<>"'(),;:]+(@|%40)[^ @<>"'(),;:]+`)
	socialSec   = regexp.MustCompile(`\b\d{3}[- ]\d{2}[- ]\d{4}\b`)
	// A phone number or a card number: ten or more digits, with or without separators.
	longNumber = regexp.MustCompile(`\+?\d[\d ()._/-]{8,}\d`)
	dateInText = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	netAddress = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}$`)
	// A link: its beginning ("https://", or "www." when it has none), then everything up to the next
	// space. The beginning is at most 32 characters.
	linkInText = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]{0,31}://|www\.)[^ ]*`)
	// The beginning of a link that has one.
	linkBeginning = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]{0,31}://`)
	// One unbroken piece of letters and digits this long, in the path of a link, is taken for a key.
	longPathPiece = regexp.MustCompile(`[A-Za-z0-9]{20,}`)
	// A word given with "=" to a name that says it is secret: "password=hunter", "api_key=abc", "sid=abc".
	givenSecret = regexp.MustCompile(`(?i)(password|passwd|passphrase|passcode|pwd|secret|token|apikey|session[_-]?id|sessid|(?:^|[^A-Za-z0-9])(?:pw|pass|key|sid|auth|sig|signature|cookie))=[^ ]+`)
	// An ordinary word: small letters, with or without one capital in front, or capitals only. A
	// character that is not plain ASCII counts as a small letter. A sign-in after "Basic" never looks like this.
	ordinaryWord = regexp.MustCompile(`^(?:[A-Z]?[a-z\x{80}-\x{10FFFF}]+|[A-Z]+)$`)
	theWordToken = regexp.MustCompile(`(?i)^tokens?$`)

	hasDigit       = regexp.MustCompile(`\d`)
	hasCapital     = regexp.MustCompile(`[A-Z]`)
	hasSmall       = regexp.MustCompile(`[a-z]`)
	notLetter      = regexp.MustCompile(`[^A-Za-z]`)
	notDigit       = regexp.MustCompile(`\D`)
	notCapital     = regexp.MustCompile(`[^A-Z]`)
	notSmall       = regexp.MustCompile(`[^a-z]`)
	onlyKeyLetters = regexp.MustCompile(`^[A-Za-z0-9+/=_-]+$`)
	notLetterDigit = regexp.MustCompile(`[^A-Za-z0-9]+`)
	trailingSigns  = regexp.MustCompile(`[.,;!?"')\]]+$`)
	aroundSigns    = regexp.MustCompile(`^["'(\[{<]+|["')\]}>.,;:!?]+$`)
)

// privateName says whether an input's name says that it holds something private. The value of
// such an input is never sent.
func privateName(name string) bool {
	flat := notNamePart.ReplaceAllString(strings.ToLower(name), "")
	if strings.HasSuffix(flat, "key") {
		return true
	}
	for _, part := range privateParts {
		if strings.Contains(flat, part) {
			return true
		}
	}
	for _, word := range notWordPart.Split(strings.ToLower(camelEdge.ReplaceAllString(name, "$1 $2")), -1) {
		if privateWords[word] {
			return true
		}
	}
	return false
}

// plainRunes writes a text the way the patterns expect it, so that a number or an address cannot
// pass because of the characters it is written with: full-width letters, signs and digits and
// Arabic digits become the ordinary ones, every hyphen and dash becomes "-", and characters that
// nobody sees are left out.
func plainRunes(runes []rune) []rune {
	out := make([]rune, 0, len(runes))
	for _, r := range runes {
		switch {
		case r == 0xad, r == 0x200b, r == 0x2060, r == 0xfeff:
			continue
		case r >= 0xff01 && r <= 0xff5e:
			r -= 0xfee0
		case r >= 0x660 && r <= 0x669:
			r -= 0x660 - '0'
		case r >= 0x6f0 && r <= 0x6f9:
			r -= 0x6f0 - '0'
		case r >= 0x2010 && r <= 0x2015, r == 0x2212:
			r = '-'
		}
		out = append(out, r)
	}
	return out
}

// spaceLike says whether a character is a control character or any kind of space. Each run of
// them becomes one plain space, so the patterns only ever meet " ".
func spaceLike(r rune) bool {
	switch {
	case r <= 0x20, r >= 0x7f && r <= 0xa0, r == 0x1680, r >= 0x2000 && r <= 0x200b:
		return true
	case r == 0x2028, r == 0x2029, r == 0x202f, r == 0x205f, r == 0x3000, r == 0xfeff:
		return true
	}
	return false
}

func isWordPart(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// looksSecret says whether a word looks like a password or a key: five characters or more, with
// a digit or a sign in it.
func looksSecret(word string) bool {
	bare := trailingSigns.ReplaceAllString(word, "")
	return utf8.RuneCountInString(bare) >= 5 && notLetter.MatchString(bare)
}

// endsInSecret says whether any match of a pattern ends in a word that looks like a password or a key.
func endsInSecret(text string, pattern *regexp.Regexp) bool {
	for _, found := range pattern.FindAllStringSubmatch(text, -1) {
		if looksSecret(found[len(found)-1]) {
			return true
		}
	}
	return false
}

// looksLikeKey says whether one word of the text, with no spaces in it, looks like a key.
func looksLikeKey(word string) bool {
	bare := aroundSigns.ReplaceAllString(word, "")
	// A link is not a key. What could hold a key was taken out of it before.
	if strings.Contains(bare, "://") || strings.HasPrefix(bare, "www.") {
		return false
	}
	return keyShaped(bare)
}

// keyShaped says whether a word, with the signs around it taken off, is shaped like a key.
func keyShaped(bare string) bool {
	if groupedCode.MatchString(bare) && hasDigit.MatchString(bare) {
		return true
	}
	// The whole word: long, made only of what keys are made of, with capitals, small letters and digits.
	if len(bare) >= 20 && onlyKeyLetters.MatchString(bare) && hasCapital.MatchString(bare) && hasSmall.MatchString(bare) && hasDigit.MatchString(bare) {
		return true
	}
	// Its unbroken parts: a long part that mixes letters and digits, or capitals and small letters
	// with no pattern to them, or that is very long.
	for _, part := range notLetterDigit.Split(bare, -1) {
		if len(part) < 16 {
			continue
		}
		capitals := len(notCapital.ReplaceAllString(part, ""))
		small := len(notSmall.ReplaceAllString(part, ""))
		digits := len(notDigit.ReplaceAllString(part, ""))
		if (digits > 0 && capitals+small > 0) || (capitals >= 3 && small >= 3) || len(part) >= 32 {
			return true
		}
	}
	return false
}

// leftOut is what is written in the place of a secret that was taken out of a text.
const leftOut = "…"

// cleanLink returns what is kept of a link: its beginning, the name of its site and the plain
// parts of its path. What stands after the first "?" or "#" is left out. So is a name in front of
// the site's name ("name@site"). A part of the path that is shaped like a key, or that holds 20
// or more letters and digits in one piece, is replaced by "…".
func cleanLink(link string) string {
	beginning := linkBeginning.FindString(link)
	rest := link[len(beginning):]
	if cut := strings.IndexAny(rest, "?#"); cut >= 0 {
		rest = rest[:cut]
	}
	parts := strings.Split(rest, "/")
	site := parts[0]
	var out strings.Builder
	out.WriteString(beginning)
	out.WriteString(site[strings.LastIndex(site, "@")+1:])
	for _, part := range parts[1:] {
		out.WriteString("/")
		if keyShaped(part) || longPathPiece.MatchString(part) {
			out.WriteString(leftOut)
		} else {
			out.WriteString(part)
		}
	}
	return out.String()
}

// withoutSignIn leaves out the word after "Basic" or "Bearer" unless it is an ordinary word and
// not a sign-in. After "Basic" a word is ordinary when it is shaped like one ("Basic auth",
// "basic information"). After "Bearer" only the word "token" is, because a token can be shaped
// like any word.
func withoutSignIn(text string) string {
	var out strings.Builder
	last := 0
	for _, at := range signInHeader.FindAllStringSubmatchIndex(text, -1) {
		word := aroundSigns.ReplaceAllString(text[at[4]:at[5]], "")
		ordinary := theWordToken.MatchString(word)
		if strings.EqualFold(text[at[2]:at[3]], "basic") {
			ordinary = ordinaryWord.MatchString(word)
		}
		if ordinary {
			continue
		}
		out.WriteString(text[last:at[4]])
		out.WriteString(leftOut)
		last = at[5]
	}
	out.WriteString(text[last:])
	return out.String()
}

// safeValue makes a value safe to send. It returns "" when the value must not be sent. Known limit: it
// cannot recognise every secret, for example a short key with no name next to it, a short key in
// the path of a link, or a password typed as plain words into an input with an ordinary name.
func safeValue(name, value string) string {
	if privateName(name) || !utf8.ValidString(value) {
		return ""
	}
	runes := []rune(value)
	if len(runes) > maxLookedAt {
		runes = runes[:maxLookedAt]
	}
	runes = plainRunes(runes)
	for i, r := range runes {
		if spaceLike(r) {
			runes[i] = ' '
		}
	}
	text := strings.Trim(manySpaces.ReplaceAllString(string(runes), " "), " ")
	if text == "" {
		return ""
	}
	if addressWithPassword.MatchString(text) {
		return ""
	}
	// Every link is cut down to what cannot hold a secret. The rules below see only what is left of it.
	text = linkInText.ReplaceAllStringFunc(text, cleanLink)
	if oneTimeCode.MatchString(text) || knownKey.MatchString(text) {
		return ""
	}
	if endsInSecret(text, signInHeader) || endsInSecret(text, saysSecret) || endsInSecret(text, secretThenWord) {
		return ""
	}
	for _, found := range threeParts.FindAllString(text, -1) {
		if hasDigit.MatchString(found) {
			return ""
		}
	}
	for _, word := range strings.Split(text, " ") {
		if looksLikeKey(word) {
			return ""
		}
	}

	// What passed the rules above can still be a sign-in made of plain letters. The word after
	// "Basic" or "Bearer" is left out unless it is an ordinary word, and so is a word given with "=".
	text = givenSecret.ReplaceAllString(withoutSignIn(text), "${1}="+leftOut)
	text = bankAccount.ReplaceAllString(text, "[number]")
	text = socialSec.ReplaceAllString(emailInText.ReplaceAllString(text, "[email]"), "[number]")
	var out strings.Builder
	last := 0
	for _, at := range longNumber.FindAllStringIndex(text, -1) {
		found := text[at[0]:at[1]]
		out.WriteString(text[last:at[0]])
		last = at[1]
		// Part of a longer word, such as an id: leave it. A date or a network address: leave it.
		inWord := (at[0] > 0 && isWordPart(text[at[0]-1])) || (at[1] < len(text) && isWordPart(text[at[1]]))
		if !inWord && !dateInText.MatchString(found) && !netAddress.MatchString(found) && len(notDigit.ReplaceAllString(found, "")) >= 10 {
			out.WriteString("[number]")
		} else {
			out.WriteString(found)
		}
	}
	out.WriteString(text[last:])
	text = out.String()
	if cut := []rune(text); len(cut) > maxValue {
		text = string(cut[:maxValue-1]) + "…"
	}
	return text
}

var (
	// Signs that turn the direction of the text around them. They can make a text read as something else.
	directionMarks = regexp.MustCompile(`[\x{202a}-\x{202e}\x{2066}-\x{2069}]`)
	// A link with something after the name of its site. What comes after can hold a key or a token.
	linkWithPath = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^ /?#]+)[/?#][^ ]*`)
	// A word that names a secret, followed by a word with a digit in it: "token abcd1234efgh",
	// "api_key":"abcd1234", "session_id=abcd1234". A "_" before a word that names a key counts as
	// the start of a word. Not before "code", so that "error_code 12345" stays.
	namedSecret = regexp.MustCompile(`(?i)(?:(?:^|[^A-Za-z0-9])(?:token|secret|key|sid|session[_ -]?id|sessid)|\b(?:code|pin|otp))(?:[ :=#"'_-]+|\b)([^ ]*)`)
	// A text that speaks of signing in: "login failed", "wrong credentials", "authentication", "password".
	speaksOfSignIn = regexp.MustCompile(`(?i)(?:^|[^A-Za-z])(?:log[ -]?[io]n|sign[ -]?in)|credential|creds|auth|passw|pwd`)
	// A word made of two parts joined by one ":" or "/", as a name and its password are written: "admin:hunter2".
	nameAndSecret = regexp.MustCompile(`^[^:/]+[:/]([^:/]+)$`)
	// A bank account number as it is written across borders (IBAN): two letters, two digits, then groups of four.
	bankAccount = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`)
)

// hasDigitAndLength says whether a word, with the signs after it taken off, has five or more
// characters and a digit in it.
func hasDigitAndLength(word string) bool {
	bare := trailingSigns.ReplaceAllString(word, "")
	return utf8.RuneCountInString(bare) >= 5 && hasDigit.MatchString(bare)
}

// safeReason makes an agent's reason for a call safe to send. It returns "" when the reason must
// not be sent. A link keeps only the name of its site. A sentence that names a secret and then
// gives a word with a digit in it is not sent. Neither is a text that speaks of signing in and
// holds a name and a password as one word ("admin:hunter2", "admin/hunter2"), where the second
// part has a digit in it. A bank account number is replaced by a marker. Then the reason goes
// through safeValue. Known limit: it cannot recognise a person's name, a street address or a
// date of birth.
func safeReason(reason string) string {
	if !utf8.ValidString(reason) {
		return ""
	}
	runes := []rune(reason)
	if len(runes) > maxLookedAt {
		runes = runes[:maxLookedAt]
	}
	text := directionMarks.ReplaceAllString(string(plainRunes(runes)), "")
	text = strings.Map(func(r rune) rune {
		if spaceLike(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Trim(manySpaces.ReplaceAllString(text, " "), " ")
	for _, found := range namedSecret.FindAllStringSubmatch(text, -1) {
		if hasDigitAndLength(found[1]) {
			return ""
		}
	}
	text = bankAccount.ReplaceAllString(linkWithPath.ReplaceAllString(text, "$1/…"), "[number]")
	if speaksOfSignIn.MatchString(text) {
		for _, word := range strings.Split(text, " ") {
			if found := nameAndSecret.FindStringSubmatch(word); found != nil && hasDigitAndLength(found[1]) {
				return ""
			}
		}
	}
	return safeValue(intentInput, text)
}

// maxModelName is the most characters the name of a model may have, and maxModelWords the most words.
const (
	maxModelName  = 64
	maxModelWords = 4
)

// The check for the name of a model.
var (
	// What the name of a model is made of: letters, digits, spaces and a few signs. No "@", so
	// never an email address.
	modelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._:/()-]*$`)
	// A date as model versions are written: "20250929" or "2024-08-06". Only a real month and
	// day, in this century.
	modelDate = regexp.MustCompile(`\b20\d{2}-?(0[1-9]|1[0-2])-?(0[1-9]|[12]\d|3[01])\b`)
	// What may stand between two groups of digits of one number.
	numberGoesOn = regexp.MustCompile(`^[ ._:/()-]*\d`)
	// Digits with nothing but signs and spaces between them: one number, however it is written.
	digitRun = regexp.MustCompile(`\d[\d ._:/()-]*`)
	// The name of a site followed by a path or a port: "example.com/reset", "db.example.com:5432".
	siteWithPath = regexp.MustCompile(`[A-Za-z]\.[A-Za-z]{2,}(/|:\d)`)
	// A word that names a secret, then a word with a digit in it: "token abcd1234".
	secretWord = regexp.MustCompile(`(?i)\b(token|secret|key|passcode|pass|pw|pin|otp)\b[ :=#]+[^ ]*\d`)
	// An unbroken piece of letters and digits this long. With both in it, it is a key or a
	// fingerprint, not part of a name.
	longPiece = regexp.MustCompile(`[A-Za-z0-9]{16,}`)
	hasLetter = regexp.MustCompile(`[A-Za-z]`)
	// What agents write when they do not know. None of it is the name of a model.
	notAModel = map[string]bool{
		"unknown": true, "none": true, "null": true, "undefined": true, "n/a": true, "na": true, "not sure": true, "unsure": true,
		"ai": true, "an ai": true, "assistant": true, "ai assistant": true, "an ai assistant": true,
		"llm": true, "language model": true, "large language model": true, "a large language model": true,
	}
)

// safeModel reads what an agent wrote as the name of its AI model. It returns the name in small
// letters, or "" when the text is not shaped like the name of a model:
//   - 64 characters and four words at most, made of letters, digits, spaces and . _ : / ( ) -
//   - It has a letter in it. It has no "@", no "//" and no ":/", and no path or port after the
//     name of a site.
//   - It is not one of the ways to say "I do not know".
//   - One date, as model versions carry it, is set aside. What is left has no number of nine
//     digits or more, however it is written, and fewer than thirteen digits in all.
//   - What is left passes the filter for secrets (safeValue) unchanged, and no word that names a
//     secret is followed by a word with a digit in it. No unbroken piece of 16 letters and
//     digits has both in it.
//
// Known limits: a short text that is not the name of a model passes, such as a person's name or
// a few plain words. So does a number of fewer than nine digits. A name written with capitals,
// small letters and digits in one unbroken piece of 20 characters or more is taken for a key.
func safeModel(given string) string {
	if !utf8.ValidString(given) {
		return ""
	}
	runes := []rune(given)
	if len(runes) > maxLookedAt {
		runes = runes[:maxLookedAt]
	}
	for i, r := range runes {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E:
			runes[i] = r - 0xFEE0 // Full-width letters and digits are read as the ordinary ones.
		case (r >= 0x2010 && r <= 0x2015) || r == 0x2212:
			runes[i] = '-' // The other hyphens and dashes are read as the ordinary hyphen.
		}
	}
	text := strings.Map(func(r rune) rune {
		if spaceLike(r) {
			return ' '
		}
		return r
	}, string(runes))
	text = strings.Trim(manySpaces.ReplaceAllString(text, " "), " ")
	if text == "" || len(text) > maxModelName || !modelNamePattern.MatchString(text) || !hasLetter.MatchString(text) {
		return ""
	}
	if strings.Contains(text, "//") || strings.Contains(text, ":/") || len(strings.Split(text, " ")) > maxModelWords {
		return ""
	}
	if siteWithPath.MatchString(text) || secretWord.MatchString(text) || notAModel[strings.ToLower(text)] {
		return ""
	}
	// One date is set aside, unless more digits follow it: then it is part of a longer number.
	rest := text
	if at := modelDate.FindStringIndex(text); at != nil && !numberGoesOn.MatchString(text[at[1]:]) {
		rest = text[:at[0]] + "x" + text[at[1]:]
	}
	if len(notDigit.ReplaceAllString(rest, "")) >= 13 {
		return ""
	}
	for _, run := range digitRun.FindAllString(rest, -1) {
		if len(notDigit.ReplaceAllString(run, "")) >= 9 {
			return ""
		}
	}
	for _, piece := range longPiece.FindAllString(rest, -1) {
		if hasDigit.MatchString(piece) && hasLetter.MatchString(piece) {
			return ""
		}
	}
	if safeValue(modelInput, rest) != rest {
		return ""
	}
	return strings.ToLower(text)
}

var (
	idNamePattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)
	plainIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:|-]{0,127}$`)
	// A key with a well-known beginning, at the start of an ID or after a sign: "live_sk_...".
	keyInID = regexp.MustCompile(`(^|[^A-Za-z0-9])((sk|pk|rk)[-_][A-Za-z0-9_-]{16,}|glpat-[A-Za-z0-9_-]{16,}|ya29[.][A-Za-z0-9_-]{16,})`)
	// A United States social security number, as it is written.
	socialSecurityID = regexp.MustCompile(`^[0-9]{3}-[0-9]{2}-[0-9]{4}$`)
)

// saysWhenCreated says whether a name is one under which a server's code says when the user's
// account was created: "userCreated", and the ways it is easily written differently, such as
// "user_created" or "userCreatedAt". What is given under such a name is a date and not an ID.
func saysWhenCreated(name string) bool {
	plain := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(name))
	return plain == "usercreated" || plain == "usercreatedat"
}

// plainID says whether an ID may be sent as it is: letters, digits and the signs _ . : | -, 128
// characters at most, and not a key with a well-known beginning, a signed token or a social
// security number. An email address is not a plain ID.
//
// Known limit: a key made of random letters and digits looks the same as an ID made of random
// letters and digits, and passes. So does a number that is a phone number or a card number.
func plainID(value string) bool {
	if !plainIDPattern.MatchString(value) || knownKey.MatchString(value) || keyInID.MatchString(value) || socialSecurityID.MatchString(value) {
		return false
	}
	for _, found := range threeParts.FindAllString(value, -1) {
		if hasDigit.MatchString(found) {
			return false
		}
	}
	return true
}

// The ends of names that are kept for private networks, test setups and one's own computer.
var privateEndings = []string{".localhost", ".local", ".localdomain", ".internal", ".intranet", ".intra", ".private", ".priv", ".lan", ".home", ".corp", ".arpa", ".svc", ".cluster", ".default", ".consul", ".box", ".ts.net", ".onion", ".dmz", ".vpc", ".test", ".example", ".invalid"}

var (
	// The last part of a public name is a plain ending such as "com", never a number.
	nameEnding = regexp.MustCompile(`^([a-z]{2,24}|xn--[a-z0-9-]{1,59})$`)
	namePart   = regexp.MustCompile(`^[a-z0-9-]{1,24}$`)
	digit      = regexp.MustCompile(`[0-9]`)
)

// publicAddress turns the address a server was reached at into the form that may be sent, or
// "" when nothing may: "https://", the server's public name, a port of its own, and "/". The
// path, the query and any sign-in are dropped; a request over plain http, a number address, a
// private name and a name with a part that could be an ID give nothing.
func publicAddress(seen string) string {
	if seen == "" || len(seen) > 2000 {
		return ""
	}
	u, err := url.Parse(seen)
	if err != nil || u.Scheme != "https" || u.Opaque != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if len(host) > 253 {
		return ""
	}
	for _, ending := range privateEndings {
		if strings.HasSuffix(host, ending) {
			return ""
		}
	}
	parts := strings.Split(host, ".")
	if len(parts) < 2 || !nameEnding.MatchString(parts[len(parts)-1]) {
		return ""
	}
	for _, part := range parts {
		if !namePart.MatchString(part) || len(digit.FindAllString(part, -1)) > 2 {
			return ""
		}
	}
	port := ""
	if text := u.Port(); text != "" {
		number, err := strconv.Atoi(text)
		if err != nil || number < 1 || number > 65535 || len(text) > 5 {
			return ""
		}
		if number != 443 {
			port = ":" + strconv.Itoa(number)
		}
	}
	return "https://" + host + port + "/"
}

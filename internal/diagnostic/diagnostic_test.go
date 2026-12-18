package diagnostic

import (
	"errors"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

func TestRedactorHandlesCommonSecretForms(t *testing.T) {
	const (
		password = "password-value"
		token    = "token-value"
	)
	text := `password="` + password + `" Authorization: Bearer ` + token + ` {"api_key":"` + token + `"} https://user:` + password + `@example.test`
	got := NewRedactor().Text(text)
	for _, secret := range []string{password, token} {
		if strings.Contains(got, secret) {
			t.Errorf("Text() = %q, contains %q", got, secret)
		}
	}
	if !strings.Contains(got, Redacted) {
		t.Errorf("Text() = %q, want redaction marker", got)
	}
}

func TestRedactorHandlesStructuralSecretVariants(t *testing.T) {
	const (
		apiKey    = "api-key-value"
		client    = "client-secret-value"
		urlSecret = "url-password-value"
		basic     = "dXNlcjpiYXNpYy1zZWNyZXQ="
		jwt       = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.signature-value"
		cookie    = "cookie-session-value"
		signature = "signature-value"
	)
	text := strings.Join([]string{
		"api_key=" + apiKey,
		"client-secret=" + client,
		"https://:" + urlSecret + "@example.test",
		"Authorization: Basic " + basic,
		"Cookie: sid=" + cookie,
		"Set-Cookie: folded=" + cookie + "\n continued-cookie-value",
		"X-Amz-Signature=" + signature,
		"JWT=" + jwt,
	}, "\n")
	got := NewRedactor().Text(text)
	for _, secret := range []string{apiKey, client, urlSecret, basic, jwt, cookie, signature} {
		if strings.Contains(got, secret) {
			t.Errorf("Text() = %q, contains %q", got, secret)
		}
	}
	if !strings.Contains(got, Redacted) {
		t.Fatalf("Text() = %q, want marker", got)
	}
}

func TestRedactorHandlesURLCredentialsMatchingURLParse(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "at sign in password",
			input: "dial postgres://admin:p@ss99@db:5432/app failed",
			want:  "dial postgres://admin:" + Redacted + "@db:5432/app failed",
		},
		{
			name:  "colon in password",
			input: "dial postgres://admin:pa:ss99@db:5432/app failed",
			want:  "dial postgres://admin:" + Redacted + "@db:5432/app failed",
		},
		{
			name:  "at sign and colon in password",
			input: "postgres://admin:p@ss:99@db/app",
			want:  "postgres://admin:" + Redacted + "@db/app",
		},
		{
			name:  "leading colon in password",
			input: "postgres://admin::p@ss@db/app",
			want:  "postgres://admin:" + Redacted + "@db/app",
		},
		{
			name:  "empty username",
			input: "postgres://:p@ss@db",
			want:  "postgres://:" + Redacted + "@db",
		},
		{
			name:  "scheme relative",
			input: "//user:pa:ss@host/path",
			want:  "//user:" + Redacted + "@host/path",
		},
		{
			name:  "query after authority",
			input: "postgres://admin:p@ss@db?sslmode=disable",
			want:  "postgres://admin:" + Redacted + "@db?sslmode=disable",
		},
		{
			name:  "fragment after authority",
			input: "postgres://admin:p@ss@db#frag",
			want:  "postgres://admin:" + Redacted + "@db#frag",
		},
		{
			name:  "fragment in password",
			input: "postgres://admin:p#ss@db/app",
			want:  "postgres://admin:" + Redacted + "@db/app",
		},
		{
			name:  "query in password",
			input: "postgres://admin:p?ss@db/app",
			want:  "postgres://admin:" + Redacted + "@db/app",
		},
		{
			name:  "at sign and fragment in password",
			input: "postgres://admin:p@ss#99@db/app",
			want:  "postgres://admin:" + Redacted + "@db/app",
		},
		{
			name:  "mysql fragment in password",
			input: "mysql://root:s3cr#t@tcp(db:3306)/x",
			want:  "mysql://root:" + Redacted + "@tcp(db:3306)/x",
		},
		{
			name:  "multiple credentials",
			input: "postgres://admin:p@ss@db/app mysql://root:pa:ss@db/x",
			want:  "postgres://admin:" + Redacted + "@db/app mysql://root:" + Redacted + "@db/x",
		},
		{
			name:  "json fields preserved",
			input: `{"dsn":"postgres://u:p@db","note":"x:y@z"}`,
			want:  `{"dsn":"postgres://u:` + Redacted + `@db","note":"x:y@z"}`,
		},
		{
			name:  "single quoted fields preserved",
			input: "dsn='postgres://u:p@db' note='x:y@z'",
			want:  "dsn='postgres://u:" + Redacted + "@db' note='x:y@z'",
		},
		{
			name:  "angle bracket boundary",
			input: "<postgres://u:p@db>",
			want:  "<postgres://u:" + Redacted + "@db>",
		},
		{
			name:  "backtick boundary",
			input: "`postgres://u:p@db`",
			want:  "`postgres://u:" + Redacted + "@db`",
		},
		{
			name:  "single quote in password",
			input: "postgres://u:p'ss@db/app",
			want:  "postgres://u:" + Redacted + "@db/app",
		},
		{
			name:  "double quote in password",
			input: "postgres://u:p\"ss@db/app",
			want:  "postgres://u:" + Redacted + "@db/app",
		},
		{
			name:  "less than in password",
			input: "postgres://u:p<ss@db/app",
			want:  "postgres://u:" + Redacted + "@db/app",
		},
		{
			name:  "greater than in password",
			input: "postgres://u:p>ss@db/app",
			want:  "postgres://u:" + Redacted + "@db/app",
		},
		{
			name:  "backtick in password",
			input: "postgres://u:p`ss@db/app",
			want:  "postgres://u:" + Redacted + "@db/app",
		},
		{
			name:  "escaped quote in json password",
			input: `{"dsn":"postgres://u:p\"ss@db"}`,
			want:  `{"dsn":"postgres://u:` + Redacted + `@db"}`,
		},
		{
			name:  "host port without userinfo",
			input: "postgres://db:5432/app",
			want:  "postgres://db:5432/app",
		},
		{
			name:  "username without password",
			input: "postgres://admin@db/app",
			want:  "postgres://admin@db/app",
		},
		{
			name:  "empty password",
			input: "postgres://admin:@db/app",
			want:  "postgres://admin:@db/app",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewRedactor().Text(tt.input); got != tt.want {
				t.Fatalf("Text(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSecretNameMatchingUsesIdentifierComponents(t *testing.T) {
	for _, name := range []string{
		"password", "passwd", "passphrase", "passcode", "pass",
		"secret", "client_secret", "clientSecret", "CLIENT_SECRET",
		"token", "access_token", "refreshToken", "id-token", "csrf_token",
		"api_key", "x-api-key", "apikey", "access_key", "private_key",
		"credential", "credentials", "oauth", "auth", "authentication",
		"authorization", "proxy-authorization", "bearer", "cookie", "set-cookie",
		"session", "sessionId", "JSESSIONID", "connect.sid", "sid",
		"jwt", "signature", "X-Amz-Signature", "sig", "hmac",
		"PGPASSWORD", "DBPASSWORD", "dbpassword", "SECRETKEY", "githubtoken",
		"authtoken", "x_signature", "MYSQL_PWD", "db-pwd", "adminPwd",
		"secrets", "tokens", "passwords", "client_secrets", "access_tokens",
		"AWS_SECRETS", "PHPSESSID", "cookies",
	} {
		if !isSecretName(name) {
			t.Errorf("isSecretName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"signal", "signup", "significant", "passed", "passthrough", "passive",
		"bypass", "compass", "side", "sidebar", "path", "pattern", "patch",
		"pwd", "PWD", "OLDPWD", "stdout", "stderr", "author", "authority", "tokenizer",
		"sessionless", "design", "certificate", "certain", "key", "public_key",
	} {
		if isSecretName(name) {
			t.Errorf("isSecretName(%q) = true, want false", name)
		}
	}
}

func TestRedactorPreservesOrdinaryLogLines(t *testing.T) {
	const input = "signal=SIGTERM\n" +
		"passed=true\n" +
		"stdout: starting server...\n" +
		"stderr: listening on :8080\n" +
		"sidebar=open\n" +
		"path=/app\n" +
		"pwd=/usr/src/app\n" +
		"pattern=*.go\n" +
		"goroutine 1 [running]:\n" +
		"main.main()\n" +
		"\t/app/main.go:12 +0x20\n"
	got := NewRedactor().Text(input)
	for _, want := range []string{
		"signal=SIGTERM",
		"passed=true",
		"stdout: starting server...",
		"stderr: listening on :8080",
		"sidebar=open",
		"path=/app",
		"pwd=/usr/src/app",
		"pattern=*.go",
		"goroutine 1 [running]:",
		"main.main()",
		"/app/main.go:12",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Text() = %q, missing ordinary log text %q", got, want)
		}
	}
}

func TestRedactorMasksUnseparatedSecretNames(t *testing.T) {
	const secret = "hunter2-value"
	for _, name := range []string{"PGPASSWORD", "SECRETKEY", "githubtoken", "MYSQL_PWD"} {
		got := NewRedactor().Text("env " + name + "=" + secret + " ready")
		if strings.Contains(got, secret) {
			t.Errorf("Text(%s=...) = %q, leaked the value", name, got)
		}
	}
}

func TestMultilineSecretExtensionKeepsFollowingLogLines(t *testing.T) {
	const trace = "goroutine 1 [running]:\nmain.main()\n\t/app/main.go:12 +0x20\n"
	for _, line := range []string{"token=abc", "password=abcd", "sid=abcd", "sig=abcd", "auth=abcd", "session=abcd", "stdout=abcd"} {
		got := NewRedactor().Text(line + "\n" + trace)
		for _, want := range []string{"goroutine 1 [running]:", "main.main()", "/app/main.go:12"} {
			if !strings.Contains(got, want) {
				t.Errorf("Text(%q) = %q, swallowed %q", line, got, want)
			}
		}
	}
	got := NewRedactor().Text("token=abc\nlevel=info msg=ready\nDone.\n")
	if !strings.Contains(got, "level=info msg=ready") || !strings.Contains(got, "Done.") {
		t.Errorf("Text() = %q, swallowed a following log line", got)
	}
	for _, input := range []string{
		"password=abcd\nDone\nexiting\n",
		"token=abcd\n--------------------\nok\n",
		"token=abc\ntoken_endpoint=https://example.com/oauth\ngoroutine 1 [running]:\n",
	} {
		got := NewRedactor().Text(input)
		for _, want := range []string{"Done", "exiting", "--------------------", "ok", "token_endpoint=", "goroutine 1 [running]:"} {
			if strings.Contains(input, want) && !strings.Contains(got, want) {
				t.Errorf("Text(%q) = %q, swallowed %q", input, got, want)
			}
		}
	}
}

func TestMultilineSecretExtensionCoversEncodedBody(t *testing.T) {
	const (
		first  = "MIIBOgIBAAJBAKj34GkxFhD90vcNLYLInFEX6Ppy1tPf9Cnzj4p4WGeKLs1Pt8Qu"
		second = "KUpRKfFLfRYC9AIKjbJTWit+CqvjWYzvQwECAwEAAQ=="
		next   = "server listening on :8080"
	)
	got := NewRedactor().Text("private_key=" + first + "\n" + second + "\n" + next + "\n")
	if strings.Contains(got, first) || strings.Contains(got, second) {
		t.Errorf("Text() = %q, leaked a wrapped key line", got)
	}
	if !strings.Contains(got, next) {
		t.Errorf("Text() = %q, swallowed the following log line", got)
	}

	const tail = "AQAB0dQ=="
	for _, prefix := range []string{
		"private_key=",
		"private_key: ",
		"level=info private_key=",
	} {
		got = NewRedactor().Text(prefix + first + "\n" + tail + "\n" + next + "\n")
		if strings.Contains(got, tail) {
			t.Errorf("Text(%q...) = %q, leaked the short padded final line", prefix, got)
		}
		if !strings.Contains(got, next) {
			t.Errorf("Text(%q...) = %q, swallowed the following log line", prefix, got)
		}
	}
}

func TestRedactorMasksDottedBearerTokens(t *testing.T) {
	const token = "ya29.a0AfH6SMBxQ9K2mN7pR4sT1vW8"
	got := NewRedactor().Text("probe failed: Bearer " + token + ".")
	want := "probe failed: Bearer " + Redacted + "."
	if got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
}

func TestRedactorHandlesQuotedMultilineAndPEMValues(t *testing.T) {
	const secret = "multiline-secret-value"
	text := "password=\"line-one\nline-two\"\n" +
		"token=line-three\nline-four\n\n" +
		"-----BEGIN PRIVATE KEY-----\n" + secret + "\n-----END PRIVATE KEY-----"
	got := NewRedactor().Text(text)
	if strings.Contains(got, secret) || strings.Contains(got, "line-one") || strings.Contains(got, "line-two") || strings.Contains(got, "line-three") {
		t.Fatalf("Text() = %q, contains multiline secret", got)
	}
	// A plain word after an unquoted credential is a following log line,
	// not a wrapped encoded body.
	if !strings.Contains(got, "line-four") {
		t.Fatalf("Text() = %q, swallowed a plain continuation line", got)
	}
	if !strings.Contains(got, `\n`) {
		t.Fatalf("Text() = %q, want escaped line break", got)
	}
}

func TestRedactorArgsCoversAttachedAndAliasFlags(t *testing.T) {
	args := []string{
		"run", "--env-file", "/tmp/private.env", "--filter", "label=token=filter-secret",
		"--volume", "/private/volume", "-ePASSWORD=attached-secret", "image", "command-secret",
	}
	got := strings.Join(NewRedactor().Args(args), " ")
	for _, secret := range []string{"private.env", "filter-secret", "/private/volume", "attached-secret", "command-secret"} {
		if strings.Contains(got, secret) {
			t.Errorf("Args() = %q, contains %q", got, secret)
		}
	}
	if !strings.Contains(got, Redacted) {
		t.Errorf("Args() = %q, want marker", got)
	}
}

// A value-taking flag missing from commandPayloadStart makes its value look
// like the image positional, so the real image and every later argument are
// redacted as command payload. --network-alias was such a miss.
func TestRedactorArgsKeepsImageAfterNetworkAlias(t *testing.T) {
	const image = "registry.example/team/app:1.2.3"
	args := []string{
		"docker", "run", "--name", "myctr", "--network", "test-net",
		"--network-alias", "db", image, "sh", "-c", "echo command-secret",
	}
	got := NewRedactor().Args(args)
	imageIndex := slices.Index(args, image)
	if imageIndex < 0 {
		t.Fatalf("test image missing from args %v", args)
	}
	if got[imageIndex] != image {
		t.Fatalf("Args() = %v, redacted the image at index %d", got, imageIndex)
	}
	if joined := strings.Join(got, " "); strings.Contains(joined, "command-secret") {
		t.Fatalf("Args() = %q, kept the command payload", joined)
	}
}

func TestRedactorUsesBoundariesForKnownValues(t *testing.T) {
	got := NewRedactor("prod").Text("production prod productionprod")
	if !strings.Contains(got, "productionprod") {
		t.Fatalf("Text() = %q, replaced a value inside a larger word", got)
	}
	if word := NewRedactor("password").Text("passwordless"); word != "passwordless" {
		t.Fatalf("Text() = %q, replaced a long value inside a larger word", word)
	}
	if short := NewRedactor("abc").Text("abc"); short != "abc" {
		t.Fatalf("Text() = %q, replaced a short boundary value", short)
	}
	if !strings.Contains(got, Redacted) {
		t.Fatalf("Text() = %q, want standalone value redacted", got)
	}
	if context := NewContextRedactor("abc").Text("xxabcxx"); strings.Contains(context, "abc") {
		t.Fatalf("context Text() = %q, want adjacent explicit value redacted", context)
	}
	if ordinary := NewRedactor().Text("tokenizer and production"); ordinary != "tokenizer and production" {
		t.Fatalf("structural Text() = %q, want ordinary words preserved", ordinary)
	}
	if shaped := NewRedactor().Text("api-key"); shaped != Redacted {
		t.Fatalf("structural Text() = %q, want short structured secret redacted", shaped)
	}
}

func TestRedactorShortContextValuesMatchAtBoundaries(t *testing.T) {
	r := NewHashedContextRedactor("1", "on", "private-value").WithShortBoundaryValues()
	const input = "connection option 1 on private-value"
	const want = "connection option [REDACTED] [REDACTED] [REDACTED]"
	if got := r.Text(input); got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
	const unrelated = "connection option 1 on shutdown"
	if got := NewHashedContextRedactor("private-value").WithShortBoundaryValues().Text(unrelated); got != unrelated {
		t.Fatalf("Text() = %q, want unchanged without a matching value", got)
	}
	if got := NewHashedRedactor("ci").WithShortBoundaryValues().Text("specification ci"); got != "specification [REDACTED]" {
		t.Fatalf("Text() = %q, want short value matched only at token boundaries", got)
	}
	if got := NewHashedContextRedactor("abc").Text("xxabcxx"); strings.Contains(got, "abc") {
		t.Fatalf("Text() = %q, want force replacement without the boundary option", got)
	}
}

func TestRedactorsComposeWithoutMutation(t *testing.T) {
	first := NewRedactor("first-secret")
	second := NewRedactor("second-secret")
	combined := first.Compose(second)
	got := combined.Text("first-secret second-secret")
	if strings.Contains(got, "first-secret") || strings.Contains(got, "second-secret") {
		t.Fatalf("composed Text() = %q", got)
	}
	if strings.Contains(first.Text("first-secret"), "first-secret") {
		t.Fatal("Compose mutated the first redactor")
	}
	if strings.Contains(second.Text("second-secret"), "second-secret") {
		t.Fatal("Compose mutated the second redactor")
	}
}

func TestSanitizeEscapesTerminalSequencesAndLineBreaks(t *testing.T) {
	got := Sanitize("before\x1b[31mred\x1b[0m\r\nafter\u2028paragraph\u2029end")
	if strings.ContainsAny(got, "\x1b\r\n\u2028\u2029") {
		t.Fatalf("Sanitize() = %q, contains terminal controls", got)
	}
	if !strings.Contains(got, `\x1b`) || !strings.Contains(got, `\r\n`) || !strings.Contains(got, `\u2028`) || !strings.Contains(got, `\u2029`) {
		t.Fatalf("Sanitize() = %q, want visible escapes", got)
	}
}

func TestStreamRedactorCarriesSecretAcrossChunks(t *testing.T) {
	const secret = "stream-boundary-secret-value"
	r := NewContextRedactor(secret)
	stream := newStreamProcessor(r, 1024*1024, nil)
	first := strings.Repeat("x", DefaultStreamOverlap-8) + "password=" + secret[:len(secret)/2]
	second := secret[len(secret)/2:] + strings.Repeat("y", DefaultStreamOverlap)
	if err := stream.write([]byte(first)); err != nil {
		t.Fatal(err)
	}
	if err := stream.write([]byte(second)); err != nil {
		t.Fatal(err)
	}
	if err := stream.close(); err != nil {
		t.Fatal(err)
	}
	got := string(stream.output)
	if strings.Contains(got, secret) || strings.Contains(got, secret[:len(secret)/2]) || strings.Contains(got, secret[len(secret)/2:]) {
		t.Fatalf("stream = %q, contains split secret", got)
	}
	if !strings.Contains(got, Redacted) {
		t.Fatalf("stream = %q, want redaction marker", got)
	}
}

func TestStreamRedactorDoesNotSplitLongStructuralValue(t *testing.T) {
	secret := strings.Repeat("b", DefaultStreamOverlap+1024)
	stream := newStreamProcessor(NewRedactor(), 2*1024*1024, nil)
	_ = stream.write([]byte("Authorization: Basic " + secret[:len(secret)/2]))
	_ = stream.write([]byte(secret[len(secret)/2:] + "\n"))
	_ = stream.close()
	got := string(stream.output)
	if strings.Contains(got, secret) || strings.Contains(got, secret[:len(secret)/2]) || strings.Contains(got, secret[len(secret)/2:]) || !strings.Contains(got, Redacted) {
		t.Fatalf("stream leaked a long structural value: len=%d", len(got))
	}
}

func TestStreamRedactorBoundsOutputAndLargeValues(t *testing.T) {
	secret := strings.Repeat("s", 4096)
	stream := newStreamProcessor(NewContextRedactor(secret), 32, nil)
	_ = stream.write([]byte("password=" + secret + strings.Repeat("z", 128*1024)))
	_ = stream.close()
	if got := string(stream.output); len(got) > 32 || strings.Contains(got, secret) {
		t.Fatalf("bounded stream = %q (len %d), want <=32 without secret", got, len(got))
	}
}

func TestRedactTailIsBoundedAndPreservesReadError(t *testing.T) {
	wantErr := errors.New("terminal read error")
	input := &errorAfterReader{data: []byte(strings.Repeat("a", 4096)), err: wantErr}
	got, err := NewRedactor().RedactTail(input, 64)
	if !errors.Is(err, wantErr) {
		t.Fatalf("RedactTail error = %v, want %v", err, wantErr)
	}
	if len(got) > 64 || !strings.Contains(got, "a") {
		t.Fatalf("tail = %q, want bounded terminal data", got)
	}
}

func redactStreamWithOverlap(t *testing.T, input string, overlap int) (string, string) {
	t.Helper()
	tail := NewTailBuffer(64 * 1024)
	var full strings.Builder
	stream := newStreamProcessor(NewRedactor(), 0, func(part []byte) {
		full.Write(part)
		_, _ = tail.Write(part)
	})
	stream.overlap = overlap
	if err := stream.writeString(input); err != nil {
		t.Fatal(err)
	}
	if err := stream.close(); err != nil {
		t.Fatal(err)
	}
	return full.String(), tail.String()
}

func TestRedactTailKeepsTailBeyondStreamWindow(t *testing.T) {
	const limit = 64 * 1024
	const smallOverlap = 256
	const normalLine = "normal informational log line\n"
	repeatLog := func(n int) string {
		return strings.Repeat(normalLine, n/len(normalLine)+1)
	}
	const (
		pemBody   = "pem-body-tail-secret"
		password  = "hunter2-tail-secret"
		bearer    = "bearer-tail-secret"
		jsonValue = "json-tail-secret"
		folded    = "folded-cookie-secret"
		rsaBody   = "rsa-body-tail-secret"
	)
	smallPEM := "-----BEGIN PRIVATE KEY-----\n" + pemBody +
		"\n-----END PRIVATE KEY-----\n"
	smallLog := repeatLog(4 * 1024)
	tailLog := repeatLog(100 * 1024)
	mediumLog := repeatLog(80 * 1024)
	longLine := strings.Repeat("a", 8*1024)
	largeRSA := "-----BEGIN RSA PRIVATE KEY-----\n" +
		strings.Repeat("A", 8*1024) + rsaBody +
		"\n-----END RSA PRIVATE KEY-----\n"
	overLimit := strings.Repeat("x", 2500*1024)
	largeLogfmt := strings.Repeat("level=info msg=\"refreshed token\"\n", 65000)
	largeApostrophe := strings.Repeat("can't refresh token ok\n", 95000)
	overflowLogs := strings.Repeat("level=info msg=\"refreshed token\"\n", 80000)
	spaceValue := strings.Repeat("secret value with spaces ", 100000)
	truncatedKey := "-----BEGIN PRIVATE KEY-----\n" +
		strings.Repeat("QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\n", 10) +
		"QUFBZQpemtruncatedsecret\n" +
		strings.Repeat("QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\n", 9)
	twoTruncated := "-----BEGIN PRIVATE KEY-----\n" +
		"QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\n" +
		"-----BEGIN RSA PRIVATE KEY-----\n" +
		"Rk9PQkFSQkFSQkFSQkFSQkFSQkFSQkFSQUJBUg==\n"
	shortFinal := "-----BEGIN PRIVATE KEY-----\n" +
		"QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\nQUJDREY=\n"
	cases := []struct {
		name          string
		input         string
		secrets       []string
		contains      string
		wantLimit     bool
		verifyOneShot bool
		useDefault    bool
	}{
		{
			name:      "small PEM before tail window",
			input:     "log start\n" + smallPEM + mediumLog + "end visible\n",
			secrets:   []string{pemBody},
			wantLimit: true,
		},
		{
			name:      "password before log output",
			input:     "password=" + password + "\n" + smallLog + "end visible\n",
			secrets:   []string{password},
			wantLimit: false,
		},
		{
			name: "bearer token before log output",
			input: "Authorization: Bearer " + bearer + "\n" + smallLog +
				"end visible\n",
			secrets: []string{bearer},
		},
		{
			name: "JSON password before log output",
			input: `{"password":"` + jsonValue + `"}` + "\n" + smallLog +
				"end visible\n",
			secrets: []string{jsonValue},
		},
		{
			name:      "PEM after log output",
			input:     smallLog + smallPEM + "end visible\n",
			secrets:   []string{pemBody},
			wantLimit: false,
		},
		{
			name:    "password before long line",
			input:   "password=" + password + "\n" + longLine + "\nend visible\n",
			secrets: []string{password},
		},
		{
			name:    "password marker in long line",
			input:   longLine + " password=" + password + "\nend visible\n",
			secrets: []string{password},
		},
		{
			name: "folded header before log output",
			input: "Set-Cookie: session=" + folded +
				"\n continued-cookie-value\n" + smallLog + "end visible\n",
			secrets: []string{folded, "continued-cookie-value"},
		},
		{
			name: "cross-line structural values",
			input: "password=\nhunter2-tail\nauth=\nauth-value-tail\n" +
				"password=\n\"quoted-tail\"\npassword\n=separator-tail\n" +
				"cookies:\n{\"foo\":\"cookie-value-tail\"}\n" +
				"private_key=QUFBQUFBQUFBQUFBQUFBQUFB\nQUJD=\n" +
				"Authorization: Bearer bearer-folded-tail\n" +
				strings.Repeat(" folded-continuation-tail\n", 100) +
				smallLog + "end visible\n",
			secrets: []string{
				"hunter2-tail", "auth-value-tail", "quoted-tail",
				"separator-tail", "cookie-value-tail", "QUJD=",
				"bearer-folded-tail", "folded-continuation-tail",
			},
			verifyOneShot: true,
		},
		{
			name: "multiple secrets per line",
			input: "token=abc password=\nhunter2-multi\n" +
				"token=\"abc\" private_key=QUFBQUFBQUFBQUFBQUFBQUFB\n" +
				"b64-multi=\n\"password\":\n\"json-multi\"\n" +
				"export password\n=export-multi\n" +
				"--password=\n\"flag-multi\"\n" + smallLog + "end visible\n",
			secrets: []string{
				"hunter2-multi", "b64-multi=", "json-multi",
				"export-multi", "flag-multi",
			},
			verifyOneShot: true,
		},
		{
			name:      "unterminated quote before log output",
			input:     "password=\"unterminated-tail\n" + smallLog + "end visible\n",
			wantLimit: false,
		},
		{
			name:      "unterminated PEM before log output",
			input:     "-----BEGIN PRIVATE KEY-----\n" + smallLog + "end visible\n",
			wantLimit: false,
		},
		{
			name:      "unterminated brace before log output",
			input:     "{\"cookie\":{\n" + smallLog + "end visible\n",
			wantLimit: false,
		},
		{
			name: "separator on its own line",
			input: "--token\n:\n'gap-token-secret'\n" +
				"log: session\n:\n'gap-session-secret'\n" + smallLog +
				"end visible\n",
			secrets:       []string{"gap-token-secret", "gap-session-secret"},
			verifyOneShot: true,
		},
		{
			name: "quoted key with separator on next line",
			input: "\"auth\"\n:\"quoted-key-secret\"\n" + smallLog +
				"end visible\n",
			secrets:       []string{"quoted-key-secret"},
			verifyOneShot: true,
		},
		{
			name:    "large RSA PEM body",
			input:   "log start\n" + largeRSA + smallLog + "end visible\n",
			secrets: []string{rsaBody},
		},
		{
			name:    "two truncated private keys",
			input:   twoTruncated + smallLog + "end visible\n",
			secrets: []string{"QUFBQUFBQUFBQUFB", "Rk9PQkFSQkFSQkFSQkFSQkFSQkFSQkFSQUJBUg=="},
		},
		{
			name:    "short final encoded key line",
			input:   shortFinal + smallLog + "end visible\n",
			secrets: []string{"QUFBQUFBQUFBQUFB", "QUJDREY="},
		},
		{
			name:    "truncated private key",
			input:   truncatedKey + smallLog + "end visible\n",
			secrets: []string{"QUFBZQpemtruncatedsecret"},
		},
		{
			name: "invalid token lines",
			input: strings.Repeat("invalid token\n", 1000) + smallLog +
				"end visible\n",
			contains: "invalid token",
		},
		{
			name: "scope session lines",
			input: strings.Repeat("scope=\"session\"\n", 1000) + smallLog +
				"end visible\n",
			contains: "scope=\"session\"",
		},
		{
			name:       "2.5 MiB token line",
			input:      "token=" + overLimit + "\n" + tailLog + "end visible\n",
			secrets:    []string{strings.Repeat("x", 1024)},
			wantLimit:  true,
			useDefault: true,
		},
		{
			name:      "logfmt lines ending quote",
			input:     largeLogfmt + "end visible\n",
			contains:  "level=info msg=\"refreshed token\"",
			wantLimit: true,
		},
		{
			name:      "apostrophe token lines",
			input:     largeApostrophe + "end visible\n",
			contains:  "can't refresh token ok",
			wantLimit: true,
		},
		{
			name: "overflow after closed value and unclosed quote",
			input: "password=\nhunter2\nopened file \"abc\n" + overflowLogs +
				"end visible\n",
			secrets: []string{"hunter2"},
		},
		{
			name: "indented folded value then unclosed quote",
			input: "password:\n  hunter2leak\nopened file \"abc\n" +
				overflowLogs + "end visible\n",
			secrets:   []string{"hunter2leak"},
			wantLimit: true,
		},
		{
			name: "indented quoted folded value then brace",
			input: "password:\n  \"hunter2leak\"\ncookies: {a\n" +
				overflowLogs + "end visible\n",
			secrets:   []string{"hunter2leak"},
			wantLimit: true,
		},
		{
			name: "huge open value with spaces",
			input: "password=\n" + spaceValue + "\n" + tailLog +
				"end visible\n",
			secrets:   []string{"secret value with spaces"},
			wantLimit: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			overlap := smallOverlap
			if tc.useDefault {
				overlap = MaxStreamOverlap
			}
			fullOutput, got := redactStreamWithOverlap(t, tc.input, overlap)
			wantTail := fullOutput
			if len(wantTail) > limit {
				wantTail = wantTail[len(wantTail)-limit:]
			}
			if got != wantTail || len(got) == 0 || len(got) > limit ||
				tc.wantLimit && len(got) != limit {
				t.Fatalf("tail length = %d (max %d), differs from full output: %v",
					len(got), limit, got != wantTail)
			}
			if !strings.Contains(got, "end visible") ||
				!strings.Contains(fullOutput, "end visible") {
				t.Fatal("lost the final visible line")
			}
			if tc.contains != "" && !strings.Contains(fullOutput, tc.contains) {
				t.Fatalf("full streamed output lost %q", tc.contains)
			}
			if tc.verifyOneShot {
				oneShot := NewRedactor().Text(tc.input)
				for _, secret := range tc.secrets {
					if !strings.Contains(oneShot, secret) &&
						strings.Contains(fullOutput, secret) {
						t.Fatalf("streamed output leaked %q removed by Text", secret)
					}
				}
			}
			if len(tc.secrets) > 0 {
				redactedAgain := ""
				if len(fullOutput) <= 64*1024 {
					redactedAgain = NewRedactor().Text(fullOutput)
				}
				for _, secret := range tc.secrets {
					if strings.Contains(got, secret) ||
						strings.Contains(fullOutput, secret) ||
						strings.Contains(redactedAgain, secret) {
						t.Fatalf("output contains %q", secret)
					}
				}
			}
		})
	}
}

func TestRedactTailKeepsPrefixBeforeBoundedGuard(t *testing.T) {
	logs := strings.Repeat("normal informational log line\n", 3000)
	for _, guard := range []string{
		"password=\"unterminated\n",
		"-----BEGIN PRIVATE KEY-----\n",
		"{\"cookie\":{\n",
	} {
		input := strings.Repeat("prefix visible line\n", 4) + guard +
			logs + "end visible\n"
		full, tail := redactStreamWithOverlap(t, input, 256)
		if !strings.Contains(full, "prefix visible line") ||
			!strings.Contains(full, "end visible") ||
			!strings.Contains(tail, "end visible") {
			t.Fatal("streamed output lost prefix or trailing line")
		}
	}
}

func TestRedactTailKeepsIndentedLinesAfterSecretWordMention(t *testing.T) {
	input := "Error: token expired\n" +
		strings.Repeat("  at stack frame\n", 4000) + "end visible\n"
	full, tail := redactStreamWithOverlap(t, input, 256)
	if !strings.Contains(full, "at stack frame") ||
		!strings.Contains(full, "end visible") ||
		!strings.Contains(tail, "end visible") {
		t.Fatal("streamed output lost indented lines or trailing line")
	}
}

// TestStreamRedactorRandomizedAgainstText generates small inputs that exceed a
// tiny overlap and checks that values redacted by one-shot Text never survive
// in the streamed output.
func TestStreamRedactorRandomizedAgainstText(t *testing.T) {
	const marker = "ZQrandomsecretmarkQZ"
	lines := []string{
		"password=" + marker,
		"password=\"" + marker + "\"",
		"password: " + marker,
		"password=",
		"password\n=" + marker,
		"password\n",
		"token=abc password=",
		"token=\"abc\" private_key=QUFBQUFBQUFBQUFBQUFBQUFB",
		"\"password\":\n\"" + marker + "\"",
		"\"password\":",
		"cookies:\n{\"foo\":\"" + marker + "\"}",
		"cookies:",
		"export password\n=" + marker,
		"--password=\n\"" + marker + "\"",
		"Authorization: Bearer " + marker,
		" Authorization: Bearer " + marker,
		"private_key=QUFBQUFBQUFBQUFBQUFBQUFB",
		"private_key=",
		"QUFBQUFBQUFBQUFBQUFBQUFB",
		"QUJD=",
		"-----BEGIN PRIVATE KEY-----",
		"-----END PRIVATE KEY-----",
		"{\"cookie\":{\"session\":\"" + marker + "\"}}",
		"{\"cookie\":{",
		"\":\"" + marker + "\"",
		"Error: token expired",
		"  " + marker,
		"  indented continuation",
		marker,
		"\"" + marker + "\"",
		"'" + marker + "'",
		"=",
		":",
		"foo=bar",
		"plain line",
		"",
		"\"" + marker + "\":",
		"\"" + marker + "\" :",
		"x=\"" + marker + "\"",
		"cookies: " + marker,
		"Set-Cookie: sid=" + marker,
		"Authorization:\n " + marker,
		"token=abc password=" + marker,
		"--token",
		"log: session",
		":",
		":\n'" + marker + "'",
		":'" + marker + "'",
		":\"" + marker + "\"",
		"\"auth\"",
		"\"session\"",
		"\"cookies\"",
		"\"auth\"\n:\"" + marker + "\"",
		"'session'\n:'" + marker + "'",
	}
	rng := rand.New(rand.NewSource(456))
	for iter := 0; iter < 600; iter++ {
		var input strings.Builder
		for count := rng.Intn(10) + 1; count > 0; count-- {
			input.WriteString(lines[rng.Intn(len(lines))])
			input.WriteByte('\n')
			if rng.Intn(12) == 0 {
				input.WriteByte('\n')
			}
		}
		raw := input.String()
		want := NewRedactor().Text(raw)
		if strings.Contains(want, marker) {
			continue
		}
		stream := newStreamProcessor(NewRedactor(), 0, nil)
		stream.overlap = 32
		if err := stream.write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := stream.close(); err != nil {
			t.Fatal(err)
		}
		if got := string(stream.output); strings.Contains(got, marker) {
			t.Fatalf("iter %d stream leaked a value redacted by Text\ninput=%q\ngot=%q",
				iter, raw, got)
		}
	}
}

func TestRedactTailBatchAbandonKeepsSecretsHidden(t *testing.T) {
	const secret = "hunter2-batch-secret"
	const filler = "normal informational log line\n"
	large := strings.Repeat(filler, 120) + "end visible\n"
	longLine := strings.Repeat("x", 4*1024)
	b64 := strings.Repeat("QUFB", 64) + secret
	inputs := []string{
		"token=abc password=\n" + secret + longLine + "\n" + large,
		"export password\n=" + secret + longLine + "\n" + large,
		"token=\"abc\" private_key=QUFBQUFBQUFBQUFBQUFBQUFB\n" + b64 +
			longLine + "\n" + large,
		strings.Repeat("a", 2*1024) + " token=abc password=\n" + secret +
			"\n" + large,
	}
	for _, input := range inputs {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			full, got := redactStreamWithOverlap(t, input, 256)
			if strings.Contains(full, secret) ||
				!strings.Contains(full, "end visible") {
				t.Fatal("full streamed output leaked the secret or lost trailing line")
			}
			if strings.Contains(got, secret) || !strings.Contains(got, "end visible") {
				t.Fatal("tail leaked the secret or lost trailing line")
			}
		})
	}
}

func TestStreamContinuationWaitsForSplitWrappedLine(t *testing.T) {
	const secret = "c2VjcmV0LXZhbHVl"
	firstLine := "private_key=QUFBQUFBQUFBQUFBQUFBQUFB\n"
	padLen := (streamChunkSize - (len(firstLine)+1)%streamChunkSize) % streamChunkSize
	if padLen < 16 {
		padLen += streamChunkSize
	}
	prefix := firstLine + strings.Repeat("Q", padLen) + "\n"
	if len(prefix)%streamChunkSize != 0 {
		t.Fatalf("test prefix length %d is not chunk aligned", len(prefix))
	}
	stream := newStreamProcessor(NewRedactor(), 0, nil)
	stream.overlap = 256
	if err := stream.writeString(prefix + "QUFBQUFB"); err != nil {
		t.Fatal(err)
	}
	rest := secret + "\n" +
		strings.Repeat("normal informational log line\n", 200) +
		"end visible\n"
	if err := stream.writeString(rest); err != nil {
		t.Fatal(err)
	}
	if err := stream.close(); err != nil {
		t.Fatal(err)
	}
	got := string(stream.output)
	if strings.Contains(got, secret) || !strings.Contains(got, "end visible") {
		t.Fatal("split wrapped line leaked its value or lost trailing output")
	}
}

func TestStreamKnownMultilineValueDoesNotPinPending(t *testing.T) {
	const value = "first line\npassword=secretvalue\nlast line"
	input := value + "\n" + strings.Repeat("normal log line\n", 1000) +
		"end visible\n"
	stream := newStreamProcessor(NewContextRedactor(value), 0, nil)
	stream.overlap = 64
	for start := 0; start < len(input); start += 32 {
		end := min(start+32, len(input))
		if err := stream.write([]byte(input[start:end])); err != nil {
			t.Fatal(err)
		}
		if len(stream.pending) > 4096 {
			t.Fatalf("pending grew to %d bytes", len(stream.pending))
		}
	}
	if err := stream.close(); err != nil {
		t.Fatal(err)
	}
	got := string(stream.output)
	if strings.Contains(got, "secretvalue") || !strings.Contains(got, "end visible") {
		t.Fatalf("output leaked the known value or lost trailing line: %q", got)
	}
}

func TestOverflowEncodedIsBounded(t *testing.T) {
	encoded := strings.Repeat("QUFB", 8) + "\n"
	body := strings.Repeat(encoded, maxStreamContinuationLines+10)
	consumed, done := (&overflowDiscard{}).consume([]byte(body))
	if !done || consumed != maxStreamContinuationLines*len(encoded) {
		t.Fatalf("encoded body consume = (%d, %v), want (%d, true)",
			consumed, done, maxStreamContinuationLines*len(encoded))
	}
}

func TestBlankOrAssignmentLine(t *testing.T) {
	for line, want := range map[string]bool{
		"":                    true,
		"   \t":               true,
		"password=next":       true,
		"api_key=next":        true,
		"api_key: next":       false,
		"plain log line":      false,
		"level=info msg=ok":   false,
		"=leading assignment": false,
	} {
		if got := blankOrAssignmentLine([]byte(line)); got != want {
			t.Errorf("blankOrAssignmentLine(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestRedactorHandlesCookieMapsAndCompactTokens(t *testing.T) {
	const (
		cookieName  = "session"
		cookieValue = "json-cookie-secret"
		jws         = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.c2lnbmF0dXJl"
		jwe         = "eyJhbGciOiJkaXIiLCJlbmMiOiJBMjU2Q0JDLUhTMjU2In0..aXY.Y2lwaGVy.dGFn"
	)
	text := `prefix {"cookie":{"` + cookieName + `":"` + cookieValue + `"},"cookies":{"theme":"dark"}} ` + jws + ` ` + jwe + ` foo.bar.baz suffix`
	got := NewRedactor().Text(text)
	for _, secret := range []string{cookieName, cookieValue, jws, jwe} {
		if strings.Contains(got, secret) {
			t.Errorf("Text() = %q, contains %q", got, secret)
		}
	}
	if !strings.Contains(got, "foo.bar.baz") || !strings.Contains(got, "prefix") || !strings.Contains(got, "suffix") {
		t.Fatalf("Text() = %q, want non-token context preserved", got)
	}
}

func TestRedactorDoesNotPartiallyMatchCompactTokens(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.c2lnbmF0dXJl"
	for _, text := range []string{
		"prefix " + token + " suffix",
		"prefix " + token + ".",
		"prefix eyJhbGciOiJub25lIn0.. suffix",
	} {
		got := NewRedactor().Text(text)
		if strings.Contains(got, token) {
			t.Fatalf("Text() = %q, contains complete token", got)
		}
	}
	for _, text := range []string{
		"prefix" + token + "suffix",
		"prefix." + token + ".suffix",
		"foo.bar.baz",
	} {
		if got := NewRedactor().Text(text); got != text {
			t.Fatalf("Text() = %q, want maximal dotted run preserved as %q", got, text)
		}
	}
}

func TestHashedRedactorDoesNotRetainPlaintext(t *testing.T) {
	const secret = "hashed-secret-value"
	r := NewHashedContextRedactor(secret)
	if len(r.source) != 0 || len(r.values) != 0 || len(r.hashes) == 0 {
		t.Fatalf("hashed redactor retained plaintext fields: source=%v values=%v hashes=%d", r.source, r.values, len(r.hashes))
	}
	if got := r.Text("prefix" + secret + "suffix"); strings.Contains(got, secret) {
		t.Fatalf("Text() = %q, contains secret", got)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := r.Text("prefixplaintextsuffix"); got != "prefixplaintextsuffix" {
		t.Fatalf("closed Text() = %q, want structural-only behavior", got)
	}
}

type errorAfterReader struct {
	data []byte
	err  error
	done bool
}

func (r *errorAfterReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		return copy(p, r.data), nil
	}
	return 0, r.err
}

func TestComposedRedactorsProtectTextAndStreams(t *testing.T) {
	base := NewHashedContextRedactor("xy", "abcdef")
	redactors := []*Redactor{
		base.WithValues("abcdeg"),
		base.Compose(NewHashedRedactor("abcdeg")),
		NewHashedRedactor("xy", "abcdef", "abcdeg").WithForce(),
	}
	const input = "(xy) abcdef abcdeg"
	const want = "([REDACTED]) [REDACTED] [REDACTED]"
	for _, r := range redactors {
		for range 2 {
			if got := r.Text(input); got != want {
				t.Fatalf("Text() = %q, want %q", got, want)
			}
			stream := newStreamProcessor(r, 1024, nil)
			for _, chunk := range []string{"(x", "y) abc", "def abcd", "eg"} {
				if err := stream.write([]byte(chunk)); err != nil {
					t.Fatal(err)
				}
			}
			if err := stream.close(); err != nil {
				t.Fatal(err)
			}
			if got := string(stream.output); got != want {
				t.Fatalf("stream = %q, want %q", got, want)
			}
		}
	}
	if err := base.Close(); err != nil {
		t.Fatal(err)
	}
	if got := base.Text(input); got != input {
		t.Fatalf("closed Text() = %q, want %q", got, input)
	}
}

func TestStreamRetainsExplicitValuesAfterSourceClose(t *testing.T) {
	const secret = "explicit-stream-context"
	r := NewHashedContextRedactor(secret)
	stream := newStreamProcessor(r, 0, nil)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stream.write([]byte(secret)); err != nil {
		t.Fatal(err)
	}
	if err := stream.close(); err != nil {
		t.Fatal(err)
	}
	if got := string(stream.output); got != Redacted {
		t.Fatalf("stream = %q, want %q", got, Redacted)
	}
}

func TestHashedWithValuesDoesNotRetainPlaintext(t *testing.T) {
	r := NewHashedContextRedactor("first").WithValues("second")
	if len(r.source) != 0 || len(r.values) != 0 {
		t.Fatal("hashed composition retained plaintext")
	}
	if got := r.Text("first second"); got != Redacted+" "+Redacted {
		t.Fatalf("Text = %q", got)
	}
}

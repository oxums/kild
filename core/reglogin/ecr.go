package reglogin

// AWS ECR. Its logins end after 12 hours, so what is saved is an access key,
// and Kild makes the login from it when a pull needs one
// (https://docs.aws.amazon.com/AmazonECR/latest/APIReference/API_GetAuthorizationToken.html),
// signed as AWS wants it (Signature Version 4,
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html).

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
)

// ecrHost is a private registry on AWS: account, region, and China's own domain.
var ecrHost = regexp.MustCompile(`^\d{12}\.dkr\.ecr(?:-fips)?\.([a-z0-9-]+)\.amazonaws\.com(\.cn)?$`)

// madeLogin is a login made of a key.
type madeLogin struct {
	login registry.Login
	until time.Time
	of    time.Time // the UpdatedAt of the key: a replaced one's login is not used
}

// ecrEndpoint is where a region's ECR answers; a test puts its own here.
var ecrEndpoint = func(region, cn string) string { return "https://api.ecr." + region + ".amazonaws.com" + cn + "/" }

func (s *Service) aws(ctx context.Context, r *record, sec secret) (_ registry.Login, err error) {
	s.mu.Lock()
	m, ok := s.made[r.ID]
	quiet := s.silent[r.ID]
	s.mu.Unlock()
	if ok && m.of.Equal(r.UpdatedAt) && s.Now().Add(SetRenewBefore.Get(s.Config, config.Instance)).Before(m.until) {
		return m.login, nil
	}
	if quiet.err != nil && s.Now().Sub(quiet.since) < SetRetry.Get(s.Config, config.Instance) {
		return registry.Login{}, quiet.err
	}
	caller := ctx
	ctx, cancel := s.timeout(ctx)
	defer cancel()
	defer func() { // every replica of every service would wait for the same silence
		if p := (*Problem)(nil); r.ID != "" && caller.Err() == nil && errors.As(err, &p) && p.Code == "unreachable" {
			s.mu.Lock()
			s.silent[r.ID] = silence{s.Now(), err}
			s.mu.Unlock()
		}
	}()
	at := ecrHost.FindStringSubmatch(r.Host)
	if at == nil {
		return registry.Login{}, fmt.Errorf("%s is not an ECR registry", r.Host)
	}
	const target, body = "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken", "{}"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ecrEndpoint(at[1], at[2]), strings.NewReader(body))
	if err != nil {
		return registry.Login{}, err
	}
	date := s.Now().UTC().Format("20060102T150405Z")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Date", date)
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("Authorization", awsAuthorization(r.Username, sec.Token, at[1], "ecr", req.URL.Host, date, target, body))
	res, err := s.http.Do(req)
	if err != nil {
		return registry.Login{}, problem(503, "unreachable", "AWS does not answer", "Kild could not reach "+req.URL.Host+" to get a login for "+r.Host+". Check this server's internet connection, then try again.")
	}
	defer func() { _ = res.Body.Close() }() // read below
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return registry.Login{}, problem(503, "unreachable", "AWS does not answer", "The answer of "+req.URL.Host+" broke off. Try again.")
	}
	var out struct {
		Type string `json:"__type"`
		Data []struct {
			Token   string  `json:"authorizationToken"`
			Expires float64 `json:"expiresAt"`
		} `json:"authorizationData"`
	}
	_ = json.Unmarshal(b, &out) // anything else is a refusal below
	if res.StatusCode != http.StatusOK || len(out.Data) == 0 {
		if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || strings.Contains(out.Type, "Throttl") {
			return registry.Login{}, problem(503, "unreachable", "AWS is busy", req.URL.Host+" takes no more questions for now, so there is no login for "+r.Host+". Try again in a minute.")
		}
		if strings.Contains(out.Type, "AccessDenied") {
			return registry.Login{}, problem(422, "aws_refused", "This key may not get a login for ECR", "Give its user the policy AmazonEC2ContainerRegistryPullOnly in AWS's IAM console, then check again.")
		}
		_, kind, _ := strings.Cut(out.Type, "#")
		return registry.Login{}, problem(422, "aws_refused", "AWS refused this access key",
			"It answered "+or(or(kind, out.Type), fmt.Sprintf("HTTP %d", res.StatusCode))+". The access key ID or the secret is wrong, the key was turned off, or this server's clock is off (timedatectl status). Make a new key in AWS's IAM console and paste both parts.")
	}
	dec, err := base64.StdEncoding.DecodeString(out.Data[0].Token)
	user, pass, ok := bytes.Cut(dec, []byte(":"))
	if err != nil || !ok {
		return registry.Login{}, problem(502, "unreachable", "AWS answered with something else", "The login for "+r.Host+" cannot be read. Try again.")
	}
	m = madeLogin{registry.Login{Username: string(user), Password: string(pass)}, time.Unix(int64(out.Data[0].Expires), 0), r.UpdatedAt}
	if r.ID != "" {
		s.mu.Lock()
		s.made[r.ID] = m
		s.mu.Unlock()
	}
	return m.login, nil
}

func awsAuthorization(key, secret, region, service, host, date, target, body string) string {
	const signed = "content-type;host;x-amz-date;x-amz-target"
	sum := func(v string) string { h := sha256.Sum256([]byte(v)); return hex.EncodeToString(h[:]) }
	mac := func(k []byte, v string) []byte { m := hmac.New(sha256.New, k); m.Write([]byte(v)); return m.Sum(nil) }
	scope := date[:8] + "/" + region + "/" + service + "/aws4_request"
	canon := "POST\n/\n\ncontent-type:application/x-amz-json-1.1\nhost:" + host + "\nx-amz-date:" + date + "\nx-amz-target:" + target + "\n\n" + signed + "\n" + sum(body)
	k := mac(mac(mac(mac([]byte("AWS4"+secret), date[:8]), region), service), "aws4_request")
	return "AWS4-HMAC-SHA256 Credential=" + key + "/" + scope + ", SignedHeaders=" + signed + ", Signature=" + hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+sum(canon)))
}

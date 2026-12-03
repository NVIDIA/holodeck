/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package eks

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
)

// presignedURL decodes an EKS token: the "k8s-aws-v1." prefix, then the
// unpadded URL-safe base64 of a presigned URL.
func presignedURL(t *testing.T, token string) *url.URL {
	t.Helper()
	encoded, ok := strings.CutPrefix(token, "k8s-aws-v1.")
	require.True(t, ok, "the token has no k8s-aws-v1. prefix")
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	u, err := url.Parse(string(raw))
	require.NoError(t, err)
	return u
}

// TestSTSTokenSource: the token is "k8s-aws-v1." and the unpadded URL-safe
// base64 of a presigned STS GetCallerIdentity URL on the client's regional
// endpoint, valid for 60s, whose signature covers the x-k8s-aws-id header.
// Presigning is local, so no request leaves the process.
// Mutations: drop the x-k8s-aws-id header -> RED; drop the X-Amz-Expires
// header -> RED; pad the base64 -> RED.
func TestSTSTokenSource(t *testing.T) {
	c := sts.New(sts.Options{
		Region:      "us-west-2",
		Credentials: credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
	})

	token, err := newSTSTokenSource(c)(t.Context(), "ci1-aaaa")
	require.NoError(t, err)
	u := presignedURL(t, token)
	require.Equal(t, "https", u.Scheme)
	// UNVERIFIED against a real token: the SDK's default regional host.
	require.Equal(t, "sts.us-west-2.amazonaws.com", u.Host)
	q := u.Query()
	require.Equal(t, "GetCallerIdentity", q.Get("Action"))
	require.Equal(t, "60", q.Get("X-Amz-Expires"))
	require.Contains(t, strings.Split(q.Get("X-Amz-SignedHeaders"), ";"), "x-k8s-aws-id")
	require.NotEmpty(t, q.Get("X-Amz-Signature"))
}

// emptyPayloadSHA256 is the SHA-256 of an empty body, the payload hash the
// STS presigner signs a GET with.
const emptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// resign presigns u again, without its signing parameters, at the time and
// with the credentials of TestSTSTokenSignsTheClusterName and with
// x-k8s-aws-id set to clusterName, and returns the new X-Amz-Signature.
func resign(t *testing.T, u *url.URL, clusterName string) string {
	t.Helper()
	q := u.Query()
	at, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	require.NoError(t, err)
	for _, k := range []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-SignedHeaders", "X-Amz-Signature"} {
		q.Del(k)
	}
	unsigned := *u
	unsigned.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, unsigned.String(), nil)
	require.NoError(t, err)
	req.Header.Set("x-k8s-aws-id", clusterName)
	signed, _, err := v4.NewSigner().PresignHTTP(t.Context(),
		aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"},
		req, emptyPayloadSHA256, "sts", "us-west-2", at)
	require.NoError(t, err)
	su, err := url.Parse(signed)
	require.NoError(t, err)
	return su.Query().Get("X-Amz-Signature")
}

// TestSTSTokenSignsTheClusterName (blind review of #961, finding 5): the
// token's signature covers x-k8s-aws-id with the value of the cluster the
// token is for: presigning the URL again with that value gives the same
// signature, and with another cluster's name a different one, so the check
// tells the two apart.
// Mutation: sign x-k8s-aws-id with another value ("x") -> the signature is
// not reproduced -> RED.
func TestSTSTokenSignsTheClusterName(t *testing.T) {
	c := sts.New(sts.Options{
		Region:      "us-west-2",
		Credentials: credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
	})

	token, err := newSTSTokenSource(c)(t.Context(), "ci1-aaaa")
	require.NoError(t, err)
	u := presignedURL(t, token)
	signature := u.Query().Get("X-Amz-Signature")
	require.NotEmpty(t, signature)

	require.Equal(t, signature, resign(t, u, "ci1-aaaa"))
	require.NotEqual(t, signature, resign(t, u, "ci1-bbbb"))
}

// TestSTSTokenSourceError: a presign that fails returns the SDK error wrapped
// with the cluster name, and no token. Mutation: ignore the presign error ->
// RED.
func TestSTSTokenSourceError(t *testing.T) {
	c := sts.New(sts.Options{
		Region: "us-west-2",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("injected")
		}),
	})

	token, err := newSTSTokenSource(c)(t.Context(), "ci1-aaaa")
	require.EqualError(t, err, "presign sts GetCallerIdentity for cluster ci1-aaaa: "+
		"operation error STS: GetCallerIdentity, get identity: get credentials: injected")
	require.Empty(t, token)
}

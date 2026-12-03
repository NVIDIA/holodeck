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
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	// tokenPrefix starts every EKS bearer token.
	tokenPrefix = "k8s-aws-v1." //nolint:gosec // G101: the fixed prefix of every EKS token, not a credential
	// clusterIDHeader names the cluster a token is for; the signature
	// covers it, so a token for one cluster is refused by another.
	clusterIDHeader = "x-k8s-aws-id"
	// tokenURLExpirySeconds is the X-Amz-Expires of the presigned URL.
	tokenURLExpirySeconds = "60"
)

// TokenSource returns a bearer token for the Kubernetes API of an EKS
// cluster. The token is a credential: it is never logged.
type TokenSource func(ctx context.Context, clusterName string) (string, error)

// newSTSTokenSource returns a TokenSource that builds the token the way
// `aws eks get-token` does: "k8s-aws-v1." and the unpadded URL-safe base64
// of an STS GetCallerIdentity URL presigned by c, with the x-k8s-aws-id
// header set to the cluster name and an expiry of 60 seconds. Presigning is
// local; the cluster's authenticator is what calls STS with the URL.
//
// UNVERIFIED: the token format comes from aws-iam-authenticator; the first
// GPU real-eks run is its test.
func newSTSTokenSource(c *sts.Client) TokenSource {
	presigner := sts.NewPresignClient(c)
	return func(ctx context.Context, clusterName string) (string, error) {
		req, err := presigner.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{},
			func(po *sts.PresignOptions) {
				po.ClientOptions = append(po.ClientOptions, func(o *sts.Options) {
					// The signer moves X-Amz-* headers into the query, so
					// the expiry lands in the URL; x-k8s-aws-id stays a
					// signed header.
					o.APIOptions = append(o.APIOptions,
						smithyhttp.AddHeaderValue(clusterIDHeader, clusterName),
						smithyhttp.AddHeaderValue("X-Amz-Expires", tokenURLExpirySeconds))
				})
			})
		if err != nil {
			return "", fmt.Errorf("presign sts GetCallerIdentity for cluster %s: %w", clusterName, err)
		}
		return tokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(req.URL)), nil
	}
}

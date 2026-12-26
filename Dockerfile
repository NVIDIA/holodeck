## Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.## 
## Licensed under the Apache License, Version 2.0 (the "License");
## you may not use this file except in compliance with the License.
## You may obtain a copy of the License at
##
##     http://www.apache.org/licenses/LICENSE-2.0 
##
## Unless required by applicable law or agreed to in writing, software
## distributed under the License is distributed on an "AS IS" BASIS,
## WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
## See the License for the specific language governing permissions and
## limitations under the License.
## 

FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS builder

WORKDIR /src
COPY . .

RUN make build-action

# The binary links to glibc, so both stages use the same Debian release. The
# shell runs the credential_process of a caller's AWS profile. The image runs
# as root, because the runner's mounts belong to a user it does not know.
FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
# Copying the directory keeps holodeck-post a link to holodeck.
COPY --from=builder /go/bin/ /go/bin/

# action.yml starts holodeck and holodeck-post by name.
ENV PATH=/go/bin:$PATH

ENTRYPOINT ["/go/bin/holodeck"]

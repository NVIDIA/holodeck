#!/bin/bash
# Copyright 2024 NVIDIA CORPORATION
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

SCRIPTS_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )"/../hack && pwd )"

DOCKERFILE_ROOT="${SCRIPTS_DIR}/.."

# Read the tag only: a digest after it (golang:<version>-<suite>@sha256:<hex>)
# has digits too.
GOLANG_VERSION=$(sed -nE 's/^FROM golang:([0-9]+(\.[0-9]+)*).*/\1/p' "${DOCKERFILE_ROOT}/Dockerfile")

echo $GOLANG_VERSION

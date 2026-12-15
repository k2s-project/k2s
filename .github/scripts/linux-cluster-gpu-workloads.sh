#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Runs on the control-plane guest after a GPU worker joins.
set -euo pipefail

node="$1"
gpu_count="$2"
sample_image="$3"
phase="$4"

kube() { sudo env KUBECONFIG=/etc/kubernetes/admin.conf kubectl "$@"; }

wait_for_pod() {
  local name="$1"
  if ! kube wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$name" --timeout=900s; then
    kube describe pod "$name" || true
    kube logs "$name" || true
    return 1
  fi
}

run_visibility_pod() {
  local name="gpu-${phase}-visibility-$1" count="$1" output seen
  kube delete pod "$name" --ignore-not-found --wait=true
  jq -n --arg name "$name" --arg node "$node" --argjson count "$count" '
    {
      apiVersion: "v1", kind: "Pod", metadata: {name: $name},
      spec: {
        restartPolicy: "Never", nodeSelector: {"kubernetes.io/hostname": $node},
        containers: [{
          name: "gpu", image: "docker.io/library/debian:trixie-slim",
          command: ["nvidia-smi", "-L"],
          resources: {limits: {"nvidia.com/gpu": $count}}
        }]
      }
    }' | kube apply -f -
  wait_for_pod "$name"
  output="$(kube logs "$name")"
  echo "$output"
  seen="$(printf '%s\n' "$output" | grep -c '^GPU ' || true)"
  test "$seen" = "$count" || {
    echo "::error::pod $name requested $count GPU(s), but nvidia-smi saw $seen"
    return 1
  }
  kube delete pod "$name" --wait=true
}

run_cuda_pod() {
  local name="gpu-${phase}-cuda" output
  kube delete pod "$name" --ignore-not-found --wait=true
  jq -n --arg name "$name" --arg node "$node" --arg image "$sample_image" '
    {
      apiVersion: "v1", kind: "Pod", metadata: {name: $name},
      spec: {
        restartPolicy: "Never", nodeSelector: {"kubernetes.io/hostname": $node},
        containers: [{
          name: "cuda", image: $image, imagePullPolicy: "IfNotPresent",
          resources: {limits: {"nvidia.com/gpu": 1}}
        }]
      }
    }' | kube apply -f -
  wait_for_pod "$name"
  output="$(kube logs "$name")"
  echo "$output"
  if ! printf '%s\n' "$output" | grep -Fq 'Test PASSED'; then
    echo "::error::CUDA sample did not report Test PASSED"
    return 1
  fi
  kube delete pod "$name" --wait=true
}

run_visibility_pod 1
# Exclusive mode can allocate all physical GPUs; time-slicing cannot request multiple replicas in one pod.
if [ "$phase" = offline ] && [ "$gpu_count" -gt 1 ]; then
  run_visibility_pod "$gpu_count"
fi
run_cuda_pod

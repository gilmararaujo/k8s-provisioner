#!/usr/bin/env bash
# Runs on the controlplane after every node joined: when Karpor AI runs Ollama
# in the cluster, pin it to node01 (labelled workload/ai=true) and reconnect
# Karpor once the model is available. No-op when Ollama is not installed.
set -uo pipefail

if ! kubectl get namespace ollama >/dev/null 2>&1; then
  echo "=== Ollama not installed, skipping AI configuration ==="
  exit 0
fi

echo "=== Karpor AI with Ollama detected ==="
echo "=== Labeling node01 for AI workloads ==="
kubectl label node node01 workload/ai=true --overwrite

echo "=== Restarting Ollama to move to node01 ==="
kubectl rollout restart deployment/ollama -n ollama

echo "=== Waiting for Ollama pod to be ready ==="
for i in $(seq 1 60); do
  if kubectl wait --for=condition=Ready pods -l app=ollama -n ollama --timeout=10s 2>/dev/null; then
    echo "Ollama pod is ready!"
    break
  fi
  echo "Waiting for Ollama pod... ($i/60)"
  sleep 5
done

echo "=== Waiting for Ollama model to be available ==="
for i in $(seq 1 60); do
  if kubectl exec -n ollama deployment/ollama -- ollama list 2>/dev/null | grep -q llama; then
    echo "Ollama model is ready!"
    break
  fi
  echo "Waiting for model... ($i/60)"
  sleep 5
done

echo "=== Restarting Karpor server to reconnect AI ==="
kubectl rollout restart deployment/karpor-server -n karpor

echo "=== Waiting for Karpor server to be ready ==="
for i in $(seq 1 30); do
  if kubectl wait --for=condition=Ready pods -l app.kubernetes.io/component=karpor-server -n karpor --timeout=10s 2>/dev/null; then
    echo "Karpor server is ready! AI should be functional."
    exit 0
  fi
  echo "Waiting for Karpor server... ($i/30)"
  sleep 5
done

#!/bin/sh
#
# cluster-heal.sh — traz o lab de volta ao estado 100% saudável depois de
# QUALQUER parada (halt, suspend ou aborted). Idempotente: se já estiver tudo
# são, não mexe em nada; se algo caiu, converge para o estado funcional.
#
# NÃO reprovisiona (isso é o cluster-up.sh). Só sobe + cura + verifica.
#
# Uso:  ./cluster-heal.sh      (rode a partir do diretório vagrant/)
#
set -u

say() { printf '\n== %s ==\n' "$1"; }

# 1. VMs no ar. 'vagrant up' sobe o que estiver parado/aborted e é no-op para o
#    que já roda. Não re-provisiona VMs já criadas (isso exigiria --provision).
say "Subindo VMs (vagrant up)"
vagrant up

# 2. Esperar o controlplane responder antes de falar com a API.
say "Aguardando o controlplane"
i=0
until vagrant ssh controlplane -c "kubectl get --raw=/readyz" >/dev/null 2>&1; do
	i=$((i + 1))
	if [ "$i" -ge 30 ]; then
		echo "controlplane não respondeu a tempo — seguindo mesmo assim"
		break
	fi
	sleep 5
done

# 3. Vault: no boot ele sobe SELADO. O serviço de auto-unseal destrava; chamá-lo
#    é idempotente (não faz nada se já destravado).
say "Destravando o Vault (se selado)"
vagrant ssh storage -c "sudo systemctl start vault-unseal.service" 2>/dev/null || true

# 4. Esperar todos os nodes Ready.
say "Aguardando nodes Ready"
vagrant ssh controlplane -c "kubectl wait --for=condition=Ready nodes --all --timeout=180s" 2>/dev/null || true

# 5. Mesh: após um SUSPEND os sidecars do Istio ficam com o workload cert (24h)
#    vencido e as UIs voltam com 'upstream connect error'. Checamos uma UI pelo
#    gateway; só reiniciamos o mesh se estiver realmente fora (evita restart à toa
#    num halt/aborted normal, onde os pods já subiram com cert novo).
GW=$(vagrant ssh controlplane -c "kubectl -n istio-system get svc istio-ingressgateway -o jsonpath='{.status.loadBalancer.ingress[0].ip}'" 2>/dev/null | tr -d '\r')
[ -z "$GW" ] && GW="192.168.56.200"

check_ui() {
	curl -sko /dev/null -m 10 -w '%{http_code}' \
		--resolve "grafana.lab.internal:443:${GW}" \
		"https://grafana.lab.internal/" 2>/dev/null
}

say "Checando o mesh (grafana via gateway ${GW})"
CODE=$(check_ui)
echo "grafana.lab.internal -> HTTP ${CODE:-sem-resposta}"

case "$CODE" in
200 | 302 | 303)
	echo "Mesh OK — nenhum restart necessário."
	;;
*)
	say "Mesh fora — reiniciando gateway + workloads do mesh"
	vagrant ssh controlplane -c '
		kubectl -n istio-system rollout restart deploy/istio-ingressgateway deploy/kiali 2>/dev/null
		for ns in default monitoring keycloak; do
			kubectl -n "$ns" rollout restart deploy 2>/dev/null
			kubectl -n "$ns" rollout restart statefulset 2>/dev/null
		done
		kubectl -n istio-system rollout status deploy/istio-ingressgateway --timeout=180s
		kubectl -n monitoring  rollout status deploy/grafana              --timeout=180s
		kubectl -n keycloak    rollout status deploy/keycloak             --timeout=180s
	' 2>/dev/null || true
	sleep 5
	CODE=$(check_ui)
	echo "grafana.lab.internal -> HTTP ${CODE:-sem-resposta} (após cura)"
	;;
esac

# 6. Resumo rápido: nodes + qualquer pod que não esteja Running/Completed.
say "Resumo"
vagrant ssh controlplane -c "
	kubectl get nodes
	echo
	echo 'Pods fora de Running/Completed (vazio = tudo são):'
	kubectl get pods -A --no-headers 2>/dev/null | grep -vE ' (Running|Completed) ' | head -20
" 2>/dev/null || true

printf '\nPronto. UIs: https://grafana.lab.internal  https://kiali.lab.internal  https://keycloak.lab.internal\n'

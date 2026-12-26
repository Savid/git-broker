#!/bin/sh
# Starts git-broker with a fake GitHub and throwaway keys:
#
#   demo-agent    an agent's container. It reaches git-broker and nothing else here
#   demo-broker   git-broker
#   demo-host     a shell on git-broker's own host, with a management login
#   demo-github   the fake GitHub, which only git-broker reaches
set -eu
cd "$(dirname "$0")/.."

./demo/down.sh
docker build -q -t git-broker:local . >/dev/null
docker build -q -t git-broker-demo -f demo/Dockerfile . >/dev/null
docker network create demo-front >/dev/null
docker network create --internal demo-back >/dev/null

data=/var/lib/git-broker

# A certificate authority, a certificate for git-broker.demo and a made-up
# GitHub token. A real setup gets its certificate from tailscale cert or ACME.
docker run --rm -v demo-data:$data git-broker-demo sh -euc '
	cd /var/lib/git-broker
	umask 077
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 30 -keyout ca.key -out ca.pem -subj "/CN=git-broker demo" 2>/dev/null
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout tls.key -out tls.csr -subj "/CN=git-broker.demo" 2>/dev/null
	echo "subjectAltName=DNS:git-broker.demo" > tls.ext
	openssl x509 -req -in tls.csr -CA ca.pem -CAkey ca.key -days 30 -out tls.pem -extfile tls.ext 2>/dev/null
	mkdir -p tokens/github.com
	echo "fake_$(openssl rand -hex 16)" > tokens/github.com/default
	rm tls.csr tls.ext ca.key
	chown -R 65532:65532 .'

login=$(docker run --rm -v demo-data:$data git-broker:local login add -name savid -can events,limits,approve,manage -from local)

docker run -d --name demo-github --network demo-back -v demo-data:$data:ro git-broker-demo \
	sh -c 'mkdir /srv/git && exec fake-github -listen :80 -dir /srv/git -token-file /var/lib/git-broker/tokens/github.com/default savid/demo savid/private' >/dev/null

docker create --name demo-broker --network demo-back -v demo-data:$data git-broker:local \
	-url https://git-broker.demo -tls-cert $data/tls.pem -tls-key $data/tls.key \
	-sign-email savid@example.com -fake-github http://demo-github >/dev/null
docker network connect --alias git-broker.demo demo-front demo-broker
docker start demo-broker >/dev/null

docker run -d --name demo-host --network container:demo-broker git-broker-demo >/dev/null
printf 'header = "Authorization: Bearer %s"\nsilent\nshow-error\n' "$login" | docker exec -i demo-host sh -c 'umask 077; cat > ~/.curlrc'

# The account an agent gets: it reads and pushes to agent/* by itself, and has
# to ask for main.
account=$(docker exec demo-host curl --fail --retry 20 --retry-connrefused --retry-delay 1 localhost:8081/api/v1/accounts --json '{
	"name": "demo-agent", "session": "12h", "grants": [
		{"repos": ["github.com/savid/demo"], "can": ["read", "pr"]},
		{"repos": ["github.com/savid/demo"], "can": ["push"], "branches": ["agent/*"]},
		{"can": ["sign"]},
		{"repos": ["github.com/savid/demo"], "can": ["push", "merge"], "branches": ["main"], "ask": true}]}')

docker run -d --name demo-agent --network demo-front git-broker-demo >/dev/null
docker exec demo-broker cat $data/ca.pem | docker exec -i demo-agent sh -c 'cat > /usr/local/share/ca-certificates/demo.crt; update-ca-certificates 2>/dev/null'
echo "$account" | docker exec -i demo-host jq -r .login | docker exec -i demo-agent sh -c 'umask 077; cat > ~/login'
docker exec demo-agent git-broker setup https://git-broker.demo /root/login
echo "$account" | docker exec -i demo-host jq -r '"savid@example.com " + .account.signingKey' | docker exec -i demo-agent sh -c 'cat > ~/allowed'
docker exec demo-agent sh -c 'git config --global user.name savid; git config --global gpg.ssh.allowedSignersFile ~/allowed; git config --global init.defaultBranch main'

cat <<'TEXT'

Ready. Open two terminals:

  docker exec -it demo-agent sh     the agent
  docker exec -it demo-host sh      you, on git-broker's own host

Then follow "Try it with a fake GitHub" in the README. make demo-down removes it all.
TEXT

#!/usr/bin/env bash
# Crypta server installer.
#
#   curl -fsSL https://raw.githubusercontent.com/cestbon0309/Crypta/main/scripts/install.sh | bash
#
# While the repository is private, pass a GitHub token that can read it:
#
#   curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" \
#     https://raw.githubusercontent.com/cestbon0309/Crypta/main/scripts/install.sh | GITHUB_TOKEN=$GITHUB_TOKEN bash
#
# Answers can be given up front instead of typed:
#   CRYPTA_DIR              where to install (default ~/crypta)
#   CRYPTA_DOMAIN           domain pointing at this server; enables automatic HTTPS
#   RCLONE_CONF             path to rclone.conf; empty = demo mode without Google Drive
#   CRYPTA_REMOTE           name of the crypt remote, if the file has several
#   TELEGRAM_BOT_TOKEN      enables the Telegram plugin
#   TELEGRAM_ALLOWED_USERS  comma separated numeric Telegram user ids
#   PIKPAK_USERNAME         PikPak account; enables pikpak:/path offline downloads
#   PIKPAK_PASSWORD         its password
#   CRYPTA_YES=1            never ask, use the values above
set -euo pipefail

REPO=${CRYPTA_REPO:-cestbon0309/Crypta}
URL=${CRYPTA_REPO_URL:-https://github.com/$REPO.git}
REF=${CRYPTA_REF:-main}
DIR=${CRYPTA_DIR:-$HOME/crypta}

say() { printf '\033[1m==> %s\033[0m\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# The script itself arrives on stdin, so questions are read from the terminal.
ask() { # ask VAR "question" [default]
	local var=$1 q=$2 def=${3:-} ans
	if [ -n "${!var+x}" ]; then return; fi
	if [ "${CRYPTA_YES:-}" = 1 ] || ! { : </dev/tty; } 2>/dev/null; then
		printf -v "$var" '%s' "$def"
		return
	fi
	read -r -p "$q${def:+ [$def]}: " ans </dev/tty || ans=
	printf -v "$var" '%s' "${ans:-$def}"
}

ask_secret() { # like ask, without showing what is typed
	local var=$1 q=$2 ans
	if [ -n "${!var+x}" ]; then return; fi
	if [ "${CRYPTA_YES:-}" = 1 ] || ! { : </dev/tty; } 2>/dev/null; then
		printf -v "$var" ''
		return
	fi
	read -r -s -p "$q: " ans </dev/tty || ans=
	echo >/dev/tty
	printf -v "$var" '%s' "$ans"
}

SUDO=
if [ "$(id -u)" != 0 ]; then
	command -v sudo >/dev/null && SUDO=sudo
fi

command -v git >/dev/null || die "git is required; install it and run this again"

if ! command -v docker >/dev/null; then
	[ "$(uname -s)" = Linux ] || die "install Docker Desktop (or another Docker engine) first, then run this again"
	say "Installing Docker"
	curl -fsSL https://get.docker.com | $SUDO sh
fi
DOCKER=docker
docker info >/dev/null 2>&1 || DOCKER="$SUDO docker"
$DOCKER info >/dev/null 2>&1 || die "Docker is installed but not running"
$DOCKER compose version >/dev/null 2>&1 || die "the Docker Compose plugin is missing (package docker-compose-plugin)"

say "Fetching Crypta into $DIR"
# The token is handed to git by a helper that reads it from the environment,
# so it is neither written to .git/config nor visible in the process list.
# Saved logins are bypassed: they must not win over the token or store it.
git_auth() {
	local origin=$URL
	[ -d "$DIR/.git" ] && origin=$(git -C "$DIR" remote get-url origin)
	# The token is for GitHub only; another origin keeps its own login.
	case ${GITHUB_TOKEN:+$origin} in
	https://github.com/*) ;;
	*)
		git "$@"
		return
		;;
	esac
	local helper rc=0
	helper=$(mktemp)
	cat >"$helper" <<'ASKPASS'
#!/bin/sh
case "$1" in
Username*) echo x-access-token ;;
*) echo "$GITHUB_TOKEN" ;;
esac
ASKPASS
	chmod 700 "$helper"
	GITHUB_TOKEN=$GITHUB_TOKEN GIT_ASKPASS=$helper GIT_TERMINAL_PROMPT=0 git -c credential.helper= "$@" || rc=$?
	rm -f "$helper"
	return $rc
}
if [ -d "$DIR/.git" ]; then
	git_auth -C "$DIR" fetch origin "$REF"
	git -C "$DIR" merge -q --ff-only FETCH_HEAD ||
		die "$DIR has changes of its own; update it by hand with git"
else
	git_auth clone --depth 1 --branch "$REF" "$URL" "$DIR" ||
		die "could not download $REPO; for a private repository set GITHUB_TOKEN"
fi
cd "$DIR"

val() { sed -n "s/^$1=//p" .env | tail -1 | tr -d '\r'; }

# A domain is often typed as an address: https://example.com/ means example.com.
domain_of() {
	local d
	read -r d _ <<<"$1" || true
	if [[ $d =~ ^[A-Za-z][A-Za-z0-9+.-]*://(.*)$ ]]; then
		d=${BASH_REMATCH[1]}
	fi
	printf '%s' "${d%%/*}"
}

if [ -f .env ]; then
	say "Keeping the existing $DIR/.env"
	# Repair a domain an earlier version saved together with its scheme.
	old=$(val CRYPTA_DOMAIN)
	new=$(domain_of "$old")
	if [ "$old" != "$new" ]; then
		say "Correcting the domain in .env to $new"
		(
			umask 077
			sed -e "s|^CRYPTA_DOMAIN=.*|CRYPTA_DOMAIN=$new|" \
				-e "s|^CRYPTA_PUBLIC_URL=https://$old[[:space:]]*\$|CRYPTA_PUBLIC_URL=https://$new|" .env >.env.new
		)
		mv .env.new .env
	fi
else
	say "Configuring"
	ask CRYPTA_DOMAIN "Domain pointing at this server, e.g. crypta.example.com (empty: no HTTPS, local network only)"
	CRYPTA_DOMAIN=$(domain_of "$CRYPTA_DOMAIN")
	ask RCLONE_CONF "Path to rclone.conf with your crypt remote (empty: demo mode without Google Drive)"
	ask TELEGRAM_BOT_TOKEN "Telegram bot token (empty: no Telegram plugin)"
	if [ -n "$TELEGRAM_BOT_TOKEN" ]; then
		ask TELEGRAM_ALLOWED_USERS "Telegram user ids allowed to use the bot, comma separated"
	fi
	ask PIKPAK_USERNAME "PikPak account, email or phone number with country code (empty: no PikPak downloads)"
	if [ -n "$PIKPAK_USERNAME" ]; then
		ask_secret PIKPAK_PASSWORD "PikPak password"
	fi
	case ${PIKPAK_USERNAME:-}${PIKPAK_PASSWORD:-} in
	*"'"* | *$'\n'*) die "a PikPak account or password with a single quote cannot be written by this installer; leave PikPak empty and add it to $DIR/.env yourself" ;;
	esac

	demo=
	if [ -n "$RCLONE_CONF" ]; then
		RCLONE_CONF=${RCLONE_CONF/#\~/$HOME}
		[ -f "$RCLONE_CONF" ] || die "$RCLONE_CONF does not exist"
		install -m 600 "$RCLONE_CONF" rclone.conf
	else
		demo=1
		[ -e rclone.conf ] || : >rclone.conf
	fi

	if [ -n "$CRYPTA_DOMAIN" ]; then
		url=https://$CRYPTA_DOMAIN
		bind=127.0.0.1:8080
	elif [ -z "$demo" ]; then
		# Pairing hands over the Drive login, so without HTTPS the port
		# stays on this machine.
		url=http://127.0.0.1:8080
		bind=127.0.0.1:8080
	else
		ip=$(hostname -I 2>/dev/null | awk '{print $1}') || ip=
		[ -n "$ip" ] || ip=$(ipconfig getifaddr en0 2>/dev/null) || ip=
		url=http://${ip:-127.0.0.1}:8080
		bind=0.0.0.0:8080
	fi

	umask 077
	cat >.env <<ENV
CRYPTA_PUBLIC_URL=$url
CRYPTA_DOMAIN=$CRYPTA_DOMAIN
RCLONE_CONF=./rclone.conf
CRYPTA_REMOTE=${CRYPTA_REMOTE:-}
CRYPTA_DEMO=$demo
CRYPTA_BIND=$bind
TELEGRAM_BOT_TOKEN=$TELEGRAM_BOT_TOKEN
TELEGRAM_ALLOWED_USERS=${TELEGRAM_ALLOWED_USERS:-}
TELEGRAM_REMOTE_DIR=Telegram
TELEGRAM_API_BASE=
PIKPAK_USERNAME='${PIKPAK_USERNAME:-}'
PIKPAK_PASSWORD='${PIKPAK_PASSWORD:-}'
PIKPAK_PROXY=
BAIDU_COOKIES=
BAIDU_BDUSS=
BAIDU_STOKEN=
BAIDU_PROXY=
BAIDU_MAX_PARALLEL=
ENV
fi

# Settings come from .env only, not from answers exported for an earlier run.
compose() {
	env -u CRYPTA_PUBLIC_URL -u CRYPTA_DOMAIN -u RCLONE_CONF -u CRYPTA_REMOTE -u CRYPTA_DEMO -u CRYPTA_BIND \
		-u TELEGRAM_BOT_TOKEN -u TELEGRAM_ALLOWED_USERS -u TELEGRAM_REMOTE_DIR -u TELEGRAM_API_BASE \
		-u TELEGRAM_LOCAL_MODE -u TELEGRAM_API_ID -u TELEGRAM_API_HASH \
		-u PIKPAK_USERNAME -u PIKPAK_PASSWORD -u PIKPAK_PROXY \
		-u BAIDU_COOKIES -u BAIDU_BDUSS -u BAIDU_STOKEN -u BAIDU_PROXY -u BAIDU_MAX_PARALLEL \
		$DOCKER compose "$@"
}

profiles=()
[ -n "$(val CRYPTA_DOMAIN)" ] && profiles+=(--profile https)
[ -n "$(val TELEGRAM_BOT_TOKEN)" ] && profiles+=(--profile telegram)
[ -n "$(val TELEGRAM_BOT_TOKEN)" ] && [ -n "$(val TELEGRAM_API_ID)" ] && profiles+=(--profile telegram-bot-api)

say "Building and starting"
compose ${profiles[@]+"${profiles[@]}"} up -d --build

say "Waiting for the server"
for _ in $(seq 60); do
	if compose exec -T core wget -qO- http://127.0.0.1:8080/healthz >/dev/null 2>&1; then
		ok=1
		break
	fi
	sleep 2
done
[ "${ok:-}" = 1 ] || die "the server did not start; see: cd $DIR && $DOCKER compose logs core"

say "Crypta is running at $(val CRYPTA_PUBLIC_URL)"
[ -n "$(val CRYPTA_DEMO)" ] && echo "Demo mode: files stay on this server. Put your rclone.conf in $DIR, clear CRYPTA_DEMO in .env and run this again to use Google Drive."
if [ -z "$(val CRYPTA_DOMAIN)" ]; then
	if [ -n "$(val CRYPTA_DEMO)" ]; then
		echo "No domain set: the app only pairs over plain http on the local network."
	else
		echo "No domain set: the server only listens on this machine. So the phone can reach it, edit $DIR/.env and run this again: set CRYPTA_DOMAIN and CRYPTA_PUBLIC_URL=https://<domain> for automatic HTTPS, or with your own HTTPS proxy set only CRYPTA_PUBLIC_URL to its address."
	fi
fi
case $(val CRYPTA_PUBLIC_URL) in
http://127.0.0.1:*) ;;
*)
	echo
	compose exec -T core crypta pair
	;;
esac
cat <<DONE

New pairing code:  cd $DIR && $DOCKER compose exec core crypta pair
Progress page:     $(val CRYPTA_PUBLIC_URL)  (token: $DOCKER compose exec core crypta token)
Update:            run this installer again
DONE

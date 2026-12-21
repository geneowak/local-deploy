#!/bin/sh
# local-deploy privileged helper: the only actions deploys run as root.
#
# `local-deploy init` installs this file as /usr/local/libexec/local-deploy/helper,
# root-owned, with a sudoers rule that lets the deploy user run it, and nothing else,
# without a password (helper mode). In sudo mode local-deploy runs the same script with
# `sudo sh -c '<script>' helper <action> ...` instead, so both modes behave identically.
#
# Every argument is validated. Site actions take <root> <site>: <root> must be listed in
# /etc/local-deploy/deploy-paths, which only root can write, and <root>/<site> must be a
# local-deploy site directory with a state.json. An action only touches that site's
# nginx files, certificate and data/ paths.
#
# Actions:
#   version                        print the protocol version
#   nginx-apply  <root> <site>     install the site's nginx files read from stdin as
#                                  "upstream <base64>" and optionally "site <base64>"
#                                  lines, run nginx -t (restoring the old files if it
#                                  fails) and reload nginx
#   nginx-remove <root> <site>     remove the site's nginx files and reload nginx
#   prepare-path <root> <site> <data/rel> <dir|file> <uid> <gid> <mode>
#                                  create a path under the site's data/ and give it,
#                                  not its contents, to uid:gid; symlinks are refused
#   cert-info    <root> <site>     print the expiry of the site's certificate, if any
#   cert-delete  <root> <site>     delete the site's certificate, if any
set -eu
umask 022

# Locations. Tests run a copy of this script with these lines replaced.
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
DEPLOY_PATHS=/etc/local-deploy/deploy-paths
NGINX_CONF_D=/etc/nginx/conf.d
NGINX_AVAILABLE=/etc/nginx/sites-available
NGINX_ENABLED=/etc/nginx/sites-enabled
LETSENCRYPT=/etc/letsencrypt
export PATH

PROTOCOL=1

die() {
	echo "local-deploy helper: $*" >&2
	exit 2
}

# check_site <root> <site> validates a site and sets SITE_DIR.
check_site() {
	case $1 in
	/*) ;;
	*) die "deploy path must be absolute: $1" ;;
	esac
	case $1 in
	*[!A-Za-z0-9/._-]* | */../* | */.. | */./* | */. | *//*) die "invalid deploy path: $1" ;;
	esac
	[ -f "$DEPLOY_PATHS" ] && grep -qxF -- "$1" "$DEPLOY_PATHS" ||
		die "$1 is not a deploy path set up by local-deploy init"
	case $2 in
	'' | *[!a-z0-9_-]*) die "invalid site name: $2" ;;
	esac
	SITE_DIR=$1/$2
	[ -d "$SITE_DIR" ] && [ ! -L "$SITE_DIR" ] || die "$SITE_DIR is not a directory"
	[ -f "$SITE_DIR/state.json" ] && [ ! -L "$SITE_DIR/state.json" ] ||
		die "$SITE_DIR is not a local-deploy site"
}

# site_domain prints the domain recorded in the site's state.json, which local-deploy
# writes with one "domain" key per line.
site_domain() {
	domain=$(sed -n 's/^  "domain": "\(.*\)",$/\1/p' "$SITE_DIR/state.json")
	case $domain in
	'' | *[!a-z0-9.-]* | .* | *..*) die "no valid domain in $SITE_DIR/state.json" ;;
	esac
	echo "$domain"
}

nginx_reload() {
	nginx -t
	systemctl reload nginx
}

# nginx_apply <site> reads the files from stdin into a root-owned directory, then
# replaces the live files, keeping backups until nginx -t accepts the result.
nginx_apply() {
	site=$1
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	while read -r kind data; do
		case $kind in
		upstream | site) printf '%s' "$data" | base64 -d >"$tmp/$kind" || die "invalid $kind data" ;;
		'') ;;
		*) die "unknown input: $kind" ;;
		esac
	done
	[ -s "$tmp/upstream" ] || die "no upstream file on stdin"

	set -- "$tmp/upstream" "$NGINX_CONF_D/$site-upstream.conf"
	if [ -s "$tmp/site" ]; then
		set -- "$@" "$tmp/site" "$NGINX_AVAILABLE/$site.conf"
	fi
	link=$NGINX_ENABLED/$site.conf
	had_link=no
	if [ -L "$link" ]; then had_link=yes; fi

	n=0
	while [ $# -gt 0 ]; do
		src=$1 dst=$2
		shift 2
		n=$((n + 1))
		if [ -f "$dst" ]; then cp -p "$dst" "$tmp/backup.$n"; fi
		echo "$dst" >"$tmp/target.$n"
		cp "$src" "$dst.local-deploy.new"
		chmod 0644 "$dst.local-deploy.new"
		mv -f "$dst.local-deploy.new" "$dst"
	done
	if [ -s "$tmp/site" ]; then ln -sfn "$NGINX_AVAILABLE/$site.conf" "$link"; fi

	if ! nginx -t; then
		i=1
		while [ $i -le $n ]; do
			dst=$(cat "$tmp/target.$i")
			if [ -f "$tmp/backup.$i" ]; then mv -f "$tmp/backup.$i" "$dst"; else rm -f "$dst"; fi
			i=$((i + 1))
		done
		if [ "$had_link" = no ]; then rm -f "$link"; fi
		die "nginx rejected the configuration of $site; the previous files are restored"
	fi
	systemctl reload nginx
}

nginx_remove() {
	rm -f "$NGINX_ENABLED/$1.conf" "$NGINX_AVAILABLE/$1.conf" "$NGINX_CONF_D/$1-upstream.conf"
	nginx_reload
}

# prepare_path <data/rel> <dir|file> <uid> <gid> <mode> walks rel one component at a
# time below the site directory, refusing symlinks, and creates what is missing.
prepare_path() {
	rel=$1 kind=$2 uid=$3 gid=$4 mode=$5
	case $rel in
	data/?*) ;;
	*) die "path must be under data/: $rel" ;;
	esac
	case /$rel/ in
	*[!A-Za-z0-9/._-]* | */../* | */./* | *//*) die "invalid path: $rel" ;;
	esac
	case $kind in
	dir | file) ;;
	*) die "kind must be dir or file: $kind" ;;
	esac
	for id in "$uid" "$gid"; do
		case $id in
		'' | *[!0-9]*) die "invalid owner id: $id" ;;
		esac
	done
	case $mode in
	[0-7][0-7][0-7] | [0-7][0-7][0-7][0-7]) ;;
	*) die "invalid mode: $mode" ;;
	esac

	cur=$SITE_DIR
	rest=$rel
	while [ -n "$rest" ]; do
		part=${rest%%/*}
		case $rest in
		*/*) rest=${rest#*/} ;;
		*) rest= ;;
		esac
		cur=$cur/$part
		[ ! -L "$cur" ] || die "refusing symlink $cur"
		if [ -z "$rest" ] && [ "$kind" = file ]; then
			[ ! -e "$cur" ] || [ -f "$cur" ] || die "$cur exists and is not a file"
			[ -e "$cur" ] || : >"$cur"
		else
			[ ! -e "$cur" ] || [ -d "$cur" ] || die "$cur exists and is not a directory"
			[ -d "$cur" ] || mkdir "$cur"
		fi
	done
	chown -h "$uid:$gid" "$cur"
	chmod "$mode" "$cur"
}

cert_info() {
	cert=$LETSENCRYPT/live/$(site_domain)/fullchain.pem
	if [ -f "$cert" ]; then openssl x509 -enddate -noout -in "$cert"; fi
}

cert_delete() {
	domain=$(site_domain)
	if [ -e "$LETSENCRYPT/live/$domain" ]; then
		certbot delete --non-interactive --cert-name "$domain"
	fi
}

[ $# -ge 1 ] || die "usage: helper <action> [args]"
action=$1
shift
case $action in
version)
	[ $# -eq 0 ] || die "version takes no arguments"
	echo "$PROTOCOL"
	;;
nginx-apply | nginx-remove | cert-info | cert-delete)
	[ $# -eq 2 ] || die "$action takes <root> <site>"
	check_site "$1" "$2"
	case $action in
	nginx-apply) nginx_apply "$2" ;;
	nginx-remove) nginx_remove "$2" ;;
	cert-info) cert_info ;;
	cert-delete) cert_delete ;;
	esac
	;;
prepare-path)
	[ $# -eq 7 ] || die "prepare-path takes <root> <site> <path> <dir|file> <uid> <gid> <mode>"
	check_site "$1" "$2"
	shift 2
	prepare_path "$@"
	;;
*)
	die "unknown action: $action"
	;;
esac

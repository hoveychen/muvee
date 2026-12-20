# traefik/local — per-stack Traefik rules

`traefik/dynamic.yml` ships inside the `muvee-traefik` image
(`/etc/traefik/dynamic/00-muvee.yml`) and updates with every release; do not
edit or mount it on the host.

Rules that exist only on this stack (extra routers, middlewares for a
specific domain) go here as `*.yml` files. The directory is mounted at
`/etc/traefik/dynamic/local`. Traefik reads it **at startup and on SIGHUP only** (the file watcher does
not cover subdirectories), so after adding or changing a file run
`docker kill -s HUP <stack>-traefik-1` — rules reload without a restart.
A broken YAML file here makes the whole file provider fail on the next
reload, so check it first (e.g. `python3 -c "import yaml,sys;yaml.safe_load(open(sys.argv[1]))" x.yml`).

Names must not collide with those in `traefik/dynamic.yml`; on a clash the
shipped rule wins (`00-muvee.yml` sorts before `local/`).

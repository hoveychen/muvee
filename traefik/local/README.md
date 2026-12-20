# traefik/local — per-stack Traefik rules

`traefik/dynamic.yml` ships inside the `muvee-traefik` image
(`/etc/traefik/dynamic/muvee.yml`) and updates with every release; do not
edit or mount it on the host.

Rules that exist only on this stack (extra routers, middlewares for a
specific domain) go here as `*.yml` files. The directory is mounted at
`/etc/traefik/dynamic/local`. Traefik reads it **at startup only**, so after
adding or changing a file run `docker restart <stack>-traefik-1`.

Names must not collide with those in `traefik/dynamic.yml`.

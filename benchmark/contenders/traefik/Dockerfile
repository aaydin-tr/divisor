# Traefik, pinned by this line only: its static config in the default path,
# and the routing it reads through the file provider.
FROM traefik:v3.8.0

COPY traefik.yml /etc/traefik/traefik.yml
COPY dynamic.yml /etc/traefik/dynamic.yml

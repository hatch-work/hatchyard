# nginx from Chainguard: no shell, no package manager, runs as user 65532,
# listens on 8080. Pinned by digest; see README.md for the scan result.
FROM cgr.dev/chainguard/nginx@sha256:4d55e189f7a719394e102b83d5037f95461d13b90eddb46a7a9e16653d10b4dc
# The whole repository is the site, apart from what .dockerignore keeps out.
COPY . /usr/share/nginx/html/
EXPOSE 8080
USER 65532

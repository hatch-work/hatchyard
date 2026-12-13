# The site's files, without the files that build and deploy it: they are
# removed here as well as kept out by .dockerignore, so they stay off the
# web even when a repository's own .dockerignore lets them in. This stage
# is not part of the image that runs.
FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab AS site
COPY . /site/
RUN rm -rf /site/.git /site/.dockerignore /site/.hatchyard /site/Dockerfile /site/deploy

# nginx from Chainguard: no shell, no package manager, runs as user 65532,
# listens on 8080. Pinned by digest; see README.md for the scan result.
FROM cgr.dev/chainguard/nginx@sha256:4d55e189f7a719394e102b83d5037f95461d13b90eddb46a7a9e16653d10b4dc
COPY --from=site /site/ /usr/share/nginx/html/
EXPOSE 8080
USER 65532

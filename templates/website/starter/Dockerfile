# The site's files. site-build.sh builds an npm project that has a build
# script (npm ci or npm install, then npm run build) and keeps only the
# folder the build made (dist, build, out or public); anything else is
# served as it is. Either way it leaves out the files that build and
# deploy the site, npm's files, .env files, source maps and server code,
# so they stay off the web even when a repository's own .dockerignore
# lets them in. This stage is not part of the image that runs.
FROM node:22.24.0-alpine@sha256:2dcba0c1231f6aeb65339ab6c76a46f4c1e5f697de5a48243abdcbf50edbc498 AS site
COPY . /src/
RUN sh /src/site-build.sh /src /site

# nginx from Chainguard: no shell, no package manager, runs as user 65532,
# listens on 8080. Pinned by digest; see README.md for the scan result.
FROM cgr.dev/chainguard/nginx@sha256:4d55e189f7a719394e102b83d5037f95461d13b90eddb46a7a9e16653d10b4dc
COPY --from=site /site/ /usr/share/nginx/html/
EXPOSE 8080
USER 65532

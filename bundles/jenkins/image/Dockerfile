# Hatchyard CI: Jenkins with the scanners baked in. It audits the code written
# into the repositories it watches and never runs any of it: the image has no
# toolchain for customer code on purpose, only scanners that read files. Image
# builds run in separate kaniko pods, never on the controller.
FROM jenkins/jenkins:2.580.3-lts-jdk21@sha256:161ec15b027ea80911256552191034bf2aaede1aa39dd06ca1fef60d9b585be5

ARG GITLEAKS_VERSION=8.30.1
ARG TRIVY_VERSION=0.76.1
ARG SEMGREP_VERSION=1.183.0

USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git python3 python3-venv \
 && rm -rf /var/lib/apt/lists/*

# gitleaks (secrets) and trivy (known vulnerabilities, Dockerfile checks, image scans).
RUN curl -fsSL "https://github.com/gitleaks/gitleaks/releases/download/v${GITLEAKS_VERSION}/gitleaks_${GITLEAKS_VERSION}_linux_x64.tar.gz" \
      | tar -C /usr/local/bin -xz gitleaks \
 && curl -fsSL "https://github.com/aquasecurity/trivy/releases/download/v${TRIVY_VERSION}/trivy_${TRIVY_VERSION}_Linux-64bit.tar.gz" \
      | tar -C /usr/local/bin -xz trivy \
 && gitleaks version && trivy --version

# semgrep (code-level findings) with the community rules vendored into the
# image, so a scan needs no network and the rules can't be swapped at run
# time. Only the languages common in small web projects are loaded.
RUN python3 -m venv /opt/semgrep \
 && /opt/semgrep/bin/pip install --no-cache-dir "semgrep==${SEMGREP_VERSION}" \
 && ln -s /opt/semgrep/bin/semgrep /usr/local/bin/semgrep \
 && git clone -q --depth 1 https://github.com/semgrep/semgrep-rules /opt/semgrep-rules \
 && rm -rf /opt/semgrep-rules/.git \
 && semgrep scan --metrics=off --disable-version-check --validate \
      --config /opt/semgrep-rules/go --config /opt/semgrep-rules/javascript \
      --config /opt/semgrep-rules/typescript --config /opt/semgrep-rules/html \
      --config /opt/semgrep-rules/dockerfile --config /opt/semgrep-rules/generic \
 && semgrep --version

# The pipelines: the scripts, the scanner settings and the Jenkinsfiles.
COPY audit/ /opt/hatchyard-audit/
COPY build/ /opt/hatchyard-build/
RUN chmod 0755 /opt/hatchyard-audit/*.sh /opt/hatchyard-build/*.sh \
 && cp /opt/hatchyard-audit/Jenkinsfile /usr/share/jenkins/ref/audit.Jenkinsfile \
 && cp /opt/hatchyard-build/Jenkinsfile /usr/share/jenkins/ref/build.Jenkinsfile

# Plugins and configuration (Configuration as Code reads casc/ at start-up).
USER jenkins
COPY --chown=jenkins:jenkins plugins.txt /usr/share/jenkins/ref/plugins.txt
RUN jenkins-plugin-cli --plugin-file /usr/share/jenkins/ref/plugins.txt
COPY --chown=jenkins:jenkins casc/ /usr/share/jenkins/ref/casc/
# Personal sign-in: casc-signin/ is casc/jenkins.yaml without its local
# sign-in (the lines between the hatchyard:local-realm markers) plus
# signin.yaml. values.yaml points Configuration as Code at it only while
# sign-in is on; jenkins_signin_test.go checks the same cut.
COPY --chown=jenkins:jenkins casc-signin/ /usr/share/jenkins/ref/casc-signin/
RUN test "$(grep -c '# hatchyard:local-realm:begin' /usr/share/jenkins/ref/casc/jenkins.yaml)" = 1 \
 && test "$(grep -c '# hatchyard:local-realm:end' /usr/share/jenkins/ref/casc/jenkins.yaml)" = 1 \
 && sed '/# hatchyard:local-realm:begin/,/# hatchyard:local-realm:end/d' /usr/share/jenkins/ref/casc/jenkins.yaml \
      > /usr/share/jenkins/ref/casc-signin/jenkins.yaml \
 && ! grep -q 'local:' /usr/share/jenkins/ref/casc-signin/jenkins.yaml
COPY --chown=jenkins:jenkins init/ /usr/share/jenkins/ref/init.groovy.d/

ENV CASC_JENKINS_CONFIG=/usr/share/jenkins/ref/casc \
    JAVA_OPTS="-Djenkins.install.runSetupWizard=false -XX:MaxRAMPercentage=40.0" \
    JENKINS_OPTS="--httpPort=8080"
EXPOSE 8080

# Runs as the jenkins user from the start; the chart's fsGroup makes the
# volume writable. Nothing in this image needs root at run time.
COPY --chown=jenkins:jenkins entrypoint.sh /usr/local/bin/hatchyard-entrypoint.sh
RUN chmod 0755 /usr/local/bin/hatchyard-entrypoint.sh
ENTRYPOINT ["/usr/local/bin/hatchyard-entrypoint.sh"]

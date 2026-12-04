// The jobs Hatchyard's Jenkins runs. Both pipelines live in the image, never
// in the customer's repository; a webhook only contributes the repository
// name, the branch and the commit, and audit.sh checks those before anything
// else happens.
def webhookToken = System.getenv('AUDIT_WEBHOOK_TOKEN') ?: ''
def skipOrgs = (System.getenv('AUDIT_SKIP_ORGS') ?: '').split(',').findAll { it }.collect { java.util.regex.Pattern.quote(it) }
def orgFilter = skipOrgs ? "(?!(${skipOrgs.join('|')})/)" : ''

// audit: one build per push to a repository of the yard organisation on the
// Gitea, started by the organisation webhook the Gitea bundle creates (the
// token arrives as "Authorization: Bearer", which the trigger accepts). Static
// checks only; the verdict goes back to Gitea as the hatchyard/audit commit
// status and to the gateway.
pipelineJob('audit') {
    description('Checks one commit without running it: secrets (gitleaks), vulnerable packages and Dockerfile (trivy), code findings (semgrep, report only). The verdict follows the install policy and goes back to Gitea as the hatchyard/audit commit status and to the gateway for the AI to read.')
    logRotator { numToKeep(500) }
    parameters {
        stringParam('REPO_FULL_NAME', '', 'org/repo on the Gitea')
        stringParam('SHA', '', 'the commit to check (40 hex characters)')
        stringParam('REF', '', 'refs/heads/<branch>')
    }
    if (webhookToken) {
        properties {
            pipelineTriggers {
                triggers {
                    genericTrigger {
                        genericVariables {
                            genericVariable { key('REPO_FULL_NAME'); value('$.repository.full_name'); expressionType('JSONPath'); regexpFilter(''); defaultValue('') }
                            genericVariable { key('SHA'); value('$.after'); expressionType('JSONPath'); regexpFilter(''); defaultValue('') }
                            genericVariable { key('REF'); value('$.ref'); expressionType('JSONPath'); regexpFilter(''); defaultValue('') }
                        }
                        token(webhookToken)
                        tokenCredentialId('')
                        causeString('Push to $REPO_FULL_NAME ($REF)')
                        printContributedVariables(false)
                        printPostContent(false)
                        silentResponse(true)
                        // Only pushes of a commit to a branch; skipped organisations and
                        // branch deletions (after = 0{40}) are ignored.
                        regexpFilterText('$REPO_FULL_NAME $REF $SHA')
                        regexpFilterExpression("^${orgFilter}[^/ ]+/[^/ ]+ refs/heads/[^ ]+ (?!0{40})[0-9a-f]{40}\$")
                    }
                }
            }
        }
    }
    definition {
        cps {
            script(new File('/usr/share/jenkins/ref/audit.Jenkinsfile').text)
            sandbox(true)
        }
    }
}

// build: builds the repository's image in a kaniko pod, pushes it to the
// registry, scans it, applies the policy and hands it to ArgoCD. Started by the
// audit job after a passing audit of a default branch (unless the repository
// opts out in .hatchyard/pipeline.yaml), or by a person or an AI through the
// gateway (jenkins.build_start); never directly by webhook.
pipelineJob('build') {
    description('Builds one commit into a container image inside the cluster (kaniko, no Docker socket), pushes it to the registry, scans the image (trivy), and, when the install policy allows, sets the image on the ArgoCD application and syncs it. The hatchyard/build commit status and the gateway record the outcome.')
    logRotator { numToKeep(200) }
    parameters {
        stringParam('REPO_FULL_NAME', '', 'org/repo on the Gitea')
        stringParam('SHA', '', 'the commit to build (40 hex characters)')
        stringParam('REF', '', 'refs/heads/<branch>')
        stringParam('DOCKERFILE', '', 'the Dockerfile, a relative path inside the repository; empty: .hatchyard/pipeline.yaml, else Dockerfile')
        stringParam('CONTEXT', '', 'the build context, a relative directory inside the repository; empty: .hatchyard/pipeline.yaml, else the root')
        stringParam('COMPONENT', '', 'which component of a multi-component repository this builds (empty for a single image)')
        stringParam('AUTO', '', 'true when the audit of a push started this build: it then does not deploy over a newer commit')
    }
    definition {
        cps {
            script(new File('/usr/share/jenkins/ref/build.Jenkinsfile').text)
            sandbox(true)
        }
    }
}

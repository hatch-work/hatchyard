// A job the Configuration as Code Job DSL makes during start-up can be lost
// when Jenkins loads its jobs from disk right afterwards (seen on the first
// start of a fresh volume: "createOrUpdateConfig for audit", then no job).
// This runs once the jobs are loaded and applies the configuration again.
import io.jenkins.plugins.casc.ConfigurationAsCode
ConfigurationAsCode.get().configure()

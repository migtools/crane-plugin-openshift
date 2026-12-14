package openshift

import (
	"strconv"

	jsonpatch "github.com/evanphx/json-patch"
	"github.com/konveyor/crane-lib/transform"
	"github.com/konveyor/crane-lib/transform/util"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const PluginVersion = "v0.1.0"

const (
	StripDefaultRBACFlag         = "strip-default-rbac"
	StripDefaultCABundleFlag     = "strip-default-cabundle"
	StripDefaultPullSecretsFlag  = "strip-default-pull-secrets"
	PullSecretReplacementFlag    = "pull-secret-replacement"
	PVCRenameMapFlag             = "pvc-rename-map"
	RegistryReplacementFlag      = "registry-replacement"
	ConvertDeploymentConfigsFlag = "convert-deploymentconfigs"
)

var authorizationGroup = "authorization.openshift.io"

// OpenShift-specific API groups. Kinds are matched together with their group
// because other APIs reuse the same kind names (for example a Shipwright
// Build has kind Build but group shipwright.io, and must be preserved).
const (
	buildGroup = "build.openshift.io"
	imageGroup = "image.openshift.io"
)

// OpenShiftTransformPlugin implements transform.Plugin for OpenShift-specific transformations.
type OpenShiftTransformPlugin struct {
	Log logrus.FieldLogger
}

func (o *OpenShiftTransformPlugin) Metadata() transform.PluginMetadata {
	return transform.PluginMetadata{
		Name:    "OpenShiftPlugin",
		Version: PluginVersion,
		OptionalFields: []transform.OptionalFields{
			{
				FlagName: StripDefaultRBACFlag,
				Help:     "Whether to strip default RBAC including builder and deployers serviceAccounts, roleBindings for admin, builders, and deployers (default: true)",
				Example:  "true",
			},
			{
				FlagName: StripDefaultCABundleFlag,
				Help:     "Whether to strip default CA Bundle (default: true)",
				Example:  "true",
			},
			{
				FlagName: StripDefaultPullSecretsFlag,
				Help:     "Whether to strip Pod, converted DeploymentConfig, and BuildConfig default pull secrets (beginning with builder/default/deployer-dockercfg-) that aren't replaced by the map param " + PullSecretReplacementFlag + " (default: true)",
				Example:  "true",
			},
			{
				FlagName: PullSecretReplacementFlag,
				Help:     "Map of pull secrets to replace in Pods, converted DeploymentConfigs, and BuildConfigs while transforming in format secret1=destsecret1,secret2=destsecret2[...]",
				Example:  "default-dockercfg-h4n7g=default-dockercfg-12345,builder-dockercfg-abcde=builder-dockercfg-12345",
			},
			{
				FlagName: RegistryReplacementFlag,
				Help:     "Map of image registry paths to swap on transform, in the format original-registry1=target-registry1,original-registry2=target-registry2...",
				Example:  "docker-registry.default.svc:5000=image-registry.openshift-image-registry.svc:5000,docker.io/foo=quay.io/bar",
			},
			{
				FlagName: PVCRenameMapFlag,
				Help:     "A comma-separated list of colon separated pvc renames.",
				Example:  "old-pvc1-name:new-pvc1-name,old-pvc2-name:new-pvc2-name",
			},
			{
				FlagName: ConvertDeploymentConfigsFlag,
				Help:     "Whether to convert compatible apps.openshift.io/v1 DeploymentConfigs to apps/v1 Deployments (default: true)",
				Example:  "false",
			},
		},
		RequestVersion:  []transform.Version{transform.V1},
		ResponseVersion: []transform.Version{transform.V1},
	}
}

func (o *OpenShiftTransformPlugin) Run(request transform.PluginRequest) (transform.PluginResponse, error) {
	u := request.Unstructured
	var patch jsonpatch.Patch
	var newResources []unstructured.Unstructured
	whiteOut := false
	inputFields, err := ParseOptionalFields(request.Extras)
	if err != nil {
		return transform.PluginResponse{}, err
	}

	if authorizationGroup == u.GetObjectKind().GroupVersionKind().GroupKind().Group {
		return transform.PluginResponse{
			Version:    string(transform.V1),
			IsWhiteOut: true,
			Patches:    patch,
		}, nil
	}

	group := u.GroupVersionKind().Group

	switch u.GetKind() {
	case "Build":
		if group == buildGroup {
			o.log().Info("found OpenShift build, adding to whiteout")
			whiteOut = true
		} else {
			o.log().Infof("found Build in group %q, not an OpenShift Build; leaving as is", group)
		}
	case "ImageStream":
		if group == imageGroup {
			namespace := u.GetNamespace()
			name := u.GetName()
			o.log().Warnf("ImageStream '%s/%s' detected - images from internal registry are NOT migrated automatically", namespace, name)
			o.log().Info("To migrate internal registry images, use tools like skopeo. Example: skopeo sync --src docker --dest docker SOURCE_REGISTRY/REPO DEST_REGISTRY/REPO")
			o.log().Info("For more information, see: https://github.com/migtools/crane/issues/452")
			whiteOut = true
		} else {
			o.log().Infof("found ImageStream in group %q, not an OpenShift ImageStream; leaving as is", group)
		}
	case "ImageStreamTag":
		if group == imageGroup {
			o.log().Info("found ImageStreamTag sub-resource, adding to whiteout")
			whiteOut = true
		} else {
			o.log().Infof("found ImageStreamTag in group %q, not an OpenShift ImageStreamTag; leaving as is", group)
		}
	case "ImageTag":
		if group == imageGroup {
			o.log().Info("found ImageTag sub-resource, adding to whiteout")
			whiteOut = true
		} else {
			o.log().Infof("found ImageTag in group %q, not an OpenShift ImageTag; leaving as is", group)
		}
	case "BuildConfig":
		if group == buildGroup {
			o.log().Info("found build config, processing")
			patch, err = UpdateBuildConfig(u, inputFields)
		} else {
			o.log().Infof("found BuildConfig in group %q, not an OpenShift BuildConfig; leaving as is", group)
		}
	case "DeploymentConfig":
		o.log().Info("found deployment config, processing")
		if inputFields.ConvertDeploymentConfigs && isDeploymentConfig(u) {
			var deployment *unstructured.Unstructured
			var warnings []string
			var skipReason string
			deployment, warnings, skipReason, err = ConvertDeploymentConfig(u, inputFields)
			if err != nil {
				break
			}
			if skipReason != "" {
				o.log().Warnf("skipping DeploymentConfig conversion for %s/%s: %s", u.GetNamespace(), u.GetName(), skipReason)
				patch, err = UpdateDeploymentConfig(u, inputFields)
				if err == nil {
					var statusPatch jsonpatch.Patch
					statusPatch, err = DeploymentConfigConversionStatusPatch(u, skipReason)
					patch = append(patch, statusPatch...)
				}
			} else {
				for _, warning := range warnings {
					o.log().Warnf("DeploymentConfig conversion for %s/%s: %s", u.GetNamespace(), u.GetName(), warning)
				}
				whiteOut = true
				newResources = append(newResources, *deployment)
			}
		} else {
			patch, err = UpdateDeploymentConfig(u, inputFields)
		}
	case "Pod":
		o.log().Info("found pod, processing")
		var pullSecretPatch, securityContextPatch, runtimePatch jsonpatch.Patch
		pullSecretPatch, err = UpdateDefaultPullSecrets(u, inputFields)
		if err != nil {
			break
		}
		securityContextPatch, err = StripSecurityContext(u)
		if err != nil {
			break
		}
		runtimePatch, err = StripPodRuntimeAnnotations(u)
		if err != nil {
			break
		}
		patch = append(pullSecretPatch, securityContextPatch...)
		patch = append(patch, runtimePatch...)
	case "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "ReplicaSet", "ReplicationController":
		o.log().Infof("found %s, stripping SCC-injected security context", u.GetKind())
		patch, err = StripSecurityContext(u)
	case "Route":
		o.log().Info("found route, processing")
		patch, err = UpdateRoute(u)
	case "ServiceAccount":
		if inputFields.StripDefaultRBAC && (u.GetName() == "builder" || u.GetName() == "deployer") {
			whiteOut = true
		} else {
			o.log().Info("found service account, processing")
			patch, err = UpdateServiceAccount(u)
		}
	case "Secret":
		if inputFields.StripDefaultRBAC {
			if sa, ok := u.GetAnnotations()["kubernetes.io/service-account.name"]; ok && (sa == "builder" || sa == "deployer" || sa == "pipeline") {
				whiteOut = true
			}
		}
	case "RoleBinding":
		o.log().Info("found role binding, processing")
		if inputFields.StripDefaultRBAC && (u.GetName() == "admin" ||
			u.GetName() == "system:deployers" ||
			u.GetName() == "system:image-builders" ||
			u.GetName() == "system:image-pullers") {
			whiteOut = true
		} else {
			patch, err = UpdateRoleBinding(u)
		}
	case "ConfigMap":
		if inputFields.StripDefaultCABundle && u.GetName() == "openshift-service-ca.crt" {
			whiteOut = true
		}
	case "ClusterServiceVersion":
		if _, ok := u.GetLabels()["olm.copiedFrom"]; ok {
			o.log().Info("found copied ClusterServiceVersion, adding to whiteout")
			whiteOut = true
		}
	}

	if err != nil {
		return transform.PluginResponse{}, err
	}
	return transform.PluginResponse{
		Version:      string(transform.V1),
		IsWhiteOut:   whiteOut,
		Patches:      patch,
		NewResources: newResources,
	}, nil
}

func (o *OpenShiftTransformPlugin) log() logrus.FieldLogger {
	if o.Log != nil {
		return o.Log
	}
	return logrus.New()
}

// OpenshiftOptionalFields contains the optional configuration fields for OpenShift transformations
type OpenshiftOptionalFields struct {
	StripDefaultRBAC         bool
	StripDefaultCABundle     bool
	StripDefaultPullSecrets  bool
	PullSecretReplacement    map[string]string
	PVCRenameMap             map[string]string
	RegistryReplacement      map[string]string
	ConvertDeploymentConfigs bool
}

// ParseOptionalFields parses the extras map into OpenshiftOptionalFields
func ParseOptionalFields(extras map[string]string) (OpenshiftOptionalFields, error) {
	fields := OpenshiftOptionalFields{
		StripDefaultRBAC:         true,
		StripDefaultCABundle:     true,
		StripDefaultPullSecrets:  true,
		ConvertDeploymentConfigs: true,
	}
	var err error
	if len(extras[StripDefaultRBACFlag]) > 0 {
		fields.StripDefaultRBAC, err = strconv.ParseBool(extras[StripDefaultRBACFlag])
		if err != nil {
			return fields, err
		}
	}
	if len(extras[StripDefaultCABundleFlag]) > 0 {
		fields.StripDefaultCABundle, err = strconv.ParseBool(extras[StripDefaultCABundleFlag])
		if err != nil {
			return fields, err
		}
	}
	if len(extras[StripDefaultPullSecretsFlag]) > 0 {
		fields.StripDefaultPullSecrets, err = strconv.ParseBool(extras[StripDefaultPullSecretsFlag])
		if err != nil {
			return fields, err
		}
	}
	if len(extras[ConvertDeploymentConfigsFlag]) > 0 {
		fields.ConvertDeploymentConfigs, err = strconv.ParseBool(extras[ConvertDeploymentConfigsFlag])
		if err != nil {
			return fields, err
		}
	}
	if len(extras[PullSecretReplacementFlag]) > 0 {
		fields.PullSecretReplacement = transform.ParseOptionalFieldMapVal(extras[PullSecretReplacementFlag])
	}
	if len(extras[RegistryReplacementFlag]) > 0 {
		fields.RegistryReplacement = transform.ParseOptionalFieldMapVal(extras[RegistryReplacementFlag])
	}
	if len(extras[PVCRenameMapFlag]) > 0 {
		pvcMap, err := util.ProcessPVCMap(extras[PVCRenameMapFlag])
		if err != nil {
			return fields, err
		}
		fields.PVCRenameMap = pvcMap
	}
	return fields, nil
}

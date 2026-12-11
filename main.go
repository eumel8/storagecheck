package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	log "github.com/gookit/slog"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	port         = "8080"
	logTemplate  = "[{{datetime}}] [{{level}}] {{caller}} {{message}} \n"
	timeout      = 10 * time.Second
	// checkTimeout is the maximum time doStorageCheck waits for the check pod
	// to reach Succeeded or Failed. If the pod stays Pending beyond this
	// deadline the function returns with a failure so the main loop is
	// unblocked and the next interval can proceed.
	checkTimeout = 10 * time.Minute
)

// Metrics
var (
	checkSuccess = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "storage_check_success_total",
			Help: "Total number of successful storage checks",
		},
	)
	checkFailure = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "storage_check_failure_total",
			Help: "Total number of failed storage checks",
		},
	)
	checkDuration = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "storage_check_duration_seconds",
			Help:    "Duration of storage checks in seconds",
			Buckets: prometheus.DefBuckets,
		},
	)
	cleanupSuccess = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "storage_check_cleanup_success_total",
			Help: "Total number of successful cleanups of previous checks",
		},
	)
	cleanupFailure = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "storage_check_cleanup_failure_total",
			Help: "Total number of failed cleanups of previous checks",
		},
	)
)

func init() {
	prometheus.MustRegister(checkSuccess, checkFailure, checkDuration, cleanupSuccess, cleanupFailure)
}

func main() {
	logLevel := os.Getenv("LOG_LEVEL")
	storageClass := os.Getenv("STORAGE_CLASS")
	intervalStr := os.Getenv("CHECK_INTERVAL")
	namespace := os.Getenv("NAMESPACE")
	image := os.Getenv("CHECK_IMAGE")
	imagePullSecretsEnv := os.Getenv("CHECK_IMAGE_PULL_SECRETS")
	checkResources, err := parseCheckResources(os.Getenv("CHECK_RESOURCES"))
	if err != nil {
		log.Errorf("Invalid CHECK_RESOURCES: %v", err)
		os.Exit(1)
	}
	var imagePullSecrets []string
	if imagePullSecretsEnv != "" {
		for _, secretName := range strings.Split(imagePullSecretsEnv, ",") {
			secretName = strings.TrimSpace(secretName)
			if secretName == "" {
				continue
			}
			imagePullSecrets = append(imagePullSecrets, secretName)
		}
	}

	switch logLevel {
	case "fatal":
		log.SetLogLevel(log.FatalLevel)
	case "trace":
		log.SetLogLevel(log.TraceLevel)
	case "debug":
		log.SetLogLevel(log.DebugLevel)
	case "error":
		log.SetLogLevel(log.ErrorLevel)
	case "warn":
		log.SetLogLevel(log.WarnLevel)
	case "info":
		log.SetLogLevel(log.InfoLevel)
	default:
		log.SetLogLevel(log.InfoLevel)
	}

	log.GetFormatter().(*log.TextFormatter).SetTemplate(logTemplate)

	if image == "" {
		image = "ghcr.io/mcsps/busybox:main"
	}
	if storageClass == "" {
		storageClass = "local-path"
	}
	interval, err := strconv.Atoi(intervalStr)
	if err != nil || interval <= 0 {
		interval = 3600 // default: 1 hour
	}

	// Prometheus endpoint
	go func() {
		log.Info("Starting Prometheus endpoint on port " + port)
		http.Handle("/metrics", LoggingMiddleware(promhttp.Handler()))
		http.Handle("/healthz", LoggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("I'm OK. And you?"))
		})))
		http.ListenAndServe("[::]:"+port, nil)
	}()

	// Kubernetes client
	config, err := rest.InClusterConfig()
	if err != nil {
		log.Error("Failed to get in-cluster config: %v", err)
		panic(err.Error())
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Error("Failed to create Kubernetes client: %v", err)
		panic(err.Error())
	}

	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	for {
		// Clean up any existing resources from previous checks before proceeding
		cleanupPreviousChecks(clientset, namespace)
		doStorageCheck(clientset, namespace, image, imagePullSecrets, checkResources)
		<-ticker.C
	}
}

func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startTime := time.Now()
		log.Infof("Received %s request for %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		next.ServeHTTP(w, r)
		duration := time.Since(startTime)
		log.Infof("Handled request for %s in %v", r.URL.Path, duration)
	})
}

func cleanupPreviousChecks(clientset kubernetes.Interface, namespace string) {

	log.Debug("Cleaning up previous checks")
	ctx := context.Background()

	// Find and delete pods from previous checks
	podList, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=storage-check",
	})

	if err == nil && len(podList.Items) > 0 {
		for _, pod := range podList.Items {
			err := clientset.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
			if err != nil {
				log.Error("Failed to delete pod %s: %v", pod.Name, err)
				cleanupFailure.Inc()
			} else {
				log.Debug("Deleted pod %s", pod.Name)
				cleanupSuccess.Inc()
			}
		}
	}

	// Find and delete PVCs from previous checks
	pvcList, err := clientset.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=storage-check",
	})

	if err == nil && len(pvcList.Items) > 0 {
		for _, pvc := range pvcList.Items {
			err := clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, pvc.Name, metav1.DeleteOptions{})
			if err != nil {
				log.Error("Failed to delete PVC %s: %v", pvc.Name, err)
				cleanupFailure.Inc()
			} else {
				log.Debug("Deleted PVC %s", pvc.Name)
				cleanupSuccess.Inc()
			}
		}
	}

	// Clean up orphaned VolumeAttachments — these are left behind when a PV
	// is deleted but the CSI external-attacher didn't remove the VA in time.
	// They block PV deletion with "persistentvolume is still attached to node".
	vaList, err := clientset.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Error("Failed to list VolumeAttachments: %v", err)
		return
	}

	for _, va := range vaList.Items {
		pvName := va.Spec.Source.PersistentVolumeName
		if pvName == nil {
			continue
		}

		_, err := clientset.CoreV1().PersistentVolumes().Get(ctx, *pvName, metav1.GetOptions{})
		if err != nil {
			// PV is gone — VA is orphaned, safe to delete
			log.Debug("Deleting orphaned VolumeAttachment %s (PV %s missing)", va.Name, *pvName)
			if err := clientset.StorageV1().VolumeAttachments().Delete(ctx, va.Name, metav1.DeleteOptions{}); err != nil {
				log.Error("Failed to delete VolumeAttachment %s: %v", va.Name, err)
				cleanupFailure.Inc()
			} else {
				cleanupSuccess.Inc()
			}
		}
	}
}

// lookup possible storage classes beside replaimPolicy Retain
func lookupStorageClass(clientset kubernetes.Interface) (string, error) {
	storageClasses, err := clientset.StorageV1().StorageClasses().List(context.Background(), metav1.ListOptions{
		LabelSelector: "reclaimPolicy!=Retain",
	})
	if err != nil {
		log.Error("Failed to list storage classes: %v", err)
		return "", err
	}
	if len(storageClasses.Items) > 0 {
		// Use the first storage class that is not Retain
		for _, sc := range storageClasses.Items {
			if sc.ReclaimPolicy != nil && *sc.ReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
				storageClass := sc.Name
				log.Debug("Using storage class: %s", storageClass)
				return storageClass, nil
			}
		}
	} else {
		log.Warn("No storage classes found")
	}
	return "", nil
}

// defaultCheckResources are the check pod container resources used when
// CHECK_RESOURCES is not set.
func defaultCheckResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("200Mi"),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10m"),
			corev1.ResourceMemory: resource.MustParse("12Mi"),
		},
	}
}

// parseCheckResources returns the check pod container resources from a JSON
// encoded ResourceRequirements, e.g. {"requests":{"cpu":"10m","memory":"12Mi"}}.
// An empty value returns defaultCheckResources.
func parseCheckResources(value string) (corev1.ResourceRequirements, error) {
	if strings.TrimSpace(value) == "" {
		return defaultCheckResources(), nil
	}
	var resources corev1.ResourceRequirements
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&resources); err != nil {
		return corev1.ResourceRequirements{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return corev1.ResourceRequirements{}, fmt.Errorf("unexpected trailing JSON data")
		}
		return corev1.ResourceRequirements{}, err
	}
	return resources, nil
}

func doStorageCheck(clientset kubernetes.Interface, namespace string, image string, imagePullSecretNames []string, resources corev1.ResourceRequirements) {

	log.Infof("Perform a storage check")
	var user = int64(1000)
	var priviledged = bool(false)
	var readonly = bool(true)
	var noneroot = bool(true)

	start := time.Now()
	ctx := context.Background()
	var imagePullSecrets []corev1.LocalObjectReference
	if len(imagePullSecretNames) > 0 {
		for _, secretName := range imagePullSecretNames {
			imagePullSecrets = append(imagePullSecrets, corev1.LocalObjectReference{Name: secretName})
		}
	}

	// lookup a storage class until we find one that is not Retain
	storageClass, err := lookupStorageClass(clientset)
	if err != nil {
		log.Error("Failed to lookup storage class: %v", err)
		checkFailure.Inc()
		return
	}

	if storageClass == "" {
		log.Error("No suitable storage class found")
		checkFailure.Inc()
		return
	}

	// we must repeadly check the env var to possibly overwrite the auto-selected storageClass
	if os.Getenv("STORAGE_CLASS") != "" {
		storageClass = os.Getenv("STORAGE_CLASS")
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "storage-check-pvc-",
			Labels: map[string]string{
				"app": "storage-check",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					"storage": resource.MustParse("1Gi"),
				},
			},
			StorageClassName: &storageClass,
		},
	}

	createdPVC, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if err != nil {
		log.Error("Failed to create PVC: %v", err)
		checkFailure.Inc()
		return
	}
	defer clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, createdPVC.Name, metav1.DeleteOptions{})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "storage-check-pod-",
			Labels: map[string]string{
				"app": "storage-check",
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			ImagePullSecrets: imagePullSecrets,
			Containers: []corev1.Container{
				{
					Name:    "checker",
					Image:   image,
					Command: []string{"sh", "-c", "echo hello > /mnt/testfile && cat /mnt/testfile"},

					LivenessProbe: &corev1.Probe{
						InitialDelaySeconds: 5,
						PeriodSeconds:       5,
						TimeoutSeconds:      1,
						SuccessThreshold:    1,
						FailureThreshold:    3,
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/healthz",
								Port: intstr.FromInt(8080),
							},
						},
					},
					Resources: resources,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: &priviledged,
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL",
								"CAP_NET_RAW"},
						},
						Privileged:             &priviledged,
						ReadOnlyRootFilesystem: &readonly,
						RunAsGroup:             &user,
						RunAsUser:              &user,
						RunAsNonRoot:           &noneroot,
					},

					VolumeMounts: []corev1.VolumeMount{
						{
							MountPath: "/mnt",
							Name:      "testvol",
						},
					},
				},
			},
			SecurityContext: &corev1.PodSecurityContext{
				FSGroup:            &user,
				RunAsGroup:         &user,
				RunAsUser:          &user,
				RunAsNonRoot:       &noneroot,
				SupplementalGroups: []int64{1000},
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},

			Volumes: []corev1.Volume{
				{
					Name: "testvol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: createdPVC.Name,
						},
					},
				},
			},
		},
	}

	createdPod, err := clientset.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		log.Error("Failed to create pod: %v", err)
		checkFailure.Inc()
		return
	}
	defer clientset.CoreV1().Pods(namespace).Delete(ctx, createdPod.Name, metav1.DeleteOptions{})

	// Wait for pod to complete, bounded by checkTimeout to prevent an
	// infinite deadlock when the pod stays in Pending (e.g. PVC never
	// binds, node scheduling failure). Fixes #62.
	waitCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	for {
		select {
		case <-waitCtx.Done():
			log.Errorf("Storage check timed out after %s waiting for pod %s to complete", checkTimeout, createdPod.Name)
			checkFailure.Inc()
			return
		default:
		}
		p, _ := clientset.CoreV1().Pods(namespace).Get(waitCtx, createdPod.Name, metav1.GetOptions{})
		if p.Status.Phase == corev1.PodSucceeded {
			log.Debug("Storage check completed successfully")
			checkSuccess.Inc()
			checkDuration.Observe(time.Since(start).Seconds())
			return
		} else if p.Status.Phase == corev1.PodFailed {
			log.Debug("Storage check failed")
			checkFailure.Inc()
			return
		}
		time.Sleep(2 * time.Second)
	}
}

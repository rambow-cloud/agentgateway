import json
import os
from pathlib import Path
import subprocess
import unittest

from verify import documents, render

HERE = Path(__file__).resolve().parent
CHART = HERE.parents[2] / "controller/install/helm/agentgateway"
LOCAL = ["-f", str(HERE / "rls.yaml")]
EXTERNAL = "extensionDeployer.enabled=false,rateLimiter.enabled=true,rateLimiter.redis.external.url=managed:6380"


def manifest(docs, kind, name):
    return next(d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name)


def container(docs, name):
    return manifest(docs, "Deployment", name)["spec"]["template"]["spec"]["containers"][0]


def env(c):
    return {e["name"]: e.get("value", e.get("valueFrom")) for e in c["env"]}


class RLS(unittest.TestCase):
    def test_per_class_templates(self):
        apis = sum((["--api-versions", "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgateway" + kind]
                    for kind in ("Budget", "Policy", "Parameters")), [])
        apis.extend(["--api-versions", "ratelimit.solo.io/v1alpha1/RateLimitConfig"])
        docs = render(CHART, *apis)
        controller = next(d for d in docs if d["kind"] == "Deployment")
        auto = env(controller["spec"]["template"]["spec"]["containers"][0])
        self.assertIn("AGW_CLASS_RLS_PORT", auto)
        self.assertNotIn("AGW_RLS_PORT", auto)
        local = next(d for d in docs if d["kind"] == "Role" and d["metadata"]["name"].endswith("-local"))
        self.assertEqual(next(r["verbs"] for r in local["rules"] if r["resources"] == ["networkpolicies"]),
                         ["get", "create", "update", "delete"])
        config = next(d for d in docs if d["kind"] == "ConfigMap" and d["metadata"]["name"].endswith("-budget-extensions"))
        self.assertEqual(set(config["data"]), {"cache.yaml", "limiter.yaml"})
        manual = render(CHART, *apis, *LOCAL)
        templates = [d for text in config["data"].values() for d in documents(text)]
        expected = [d for d in manual if d["metadata"]["name"] in ("rate-limiter", "ext-cache")]
        self.assertEqual(len(templates), 5)
        self.assertCountEqual(templates, expected)
        self.assertFalse(any(d["metadata"]["name"] in ("rate-limiter", "ext-cache", "rate-limiter-identity",
                                                       "ext-cache-password") for d in docs))
        def checksum(items):
            pod = next(d for d in items if d["kind"] == "Deployment")["spec"]["template"]
            self.assertIn({"name": "budget-extensions", "mountPath": "/etc/budget-extensions", "readOnly": True},
                          pod["spec"]["containers"][0]["volumeMounts"])
            return pod["metadata"]["annotations"]["checksum/budget-extensions"]
        self.assertNotEqual(checksum(docs), checksum(render(CHART, *apis, "--set", "rateLimiter.image.tag=v1.2.3")))
        pg = render(CHART, *apis, "--set", "budgets.backend=postgres,database.url.secretName=db,"
                    "database.url.secretKey=url,controller.xds.mode=either")
        disabled = render(CHART, *apis, "--set", "extensionDeployer.enabled=false")
        self.assertEqual(env(next(d for d in disabled if d["kind"] == "Deployment")
                             ["spec"]["template"]["spec"]["containers"][0])["AGW_DISABLE_EXTENSION_DEPLOYER"], "true")
        with self.assertRaises(subprocess.CalledProcessError):
            render(CHART, "--set-string", "controller.extraEnv.AGW_DISABLE_EXTENSION_DEPLOYER=false")
        for inactive in (manual, render(CHART, *apis[:-2]), disabled, pg):
            self.assertFalse(any(d["metadata"]["name"] == config["metadata"]["name"] for d in inactive))

    def test_shared_services(self):
        ref = json.loads((Path(os.environ["AGW_CONTRACTS"]) / "kubernetes-rls.json").read_bytes())
        docs = render(CHART, *LOCAL)
        for name in ("ext-cache", "rate-limiter"):
            for field in ("resources", "securityContext", "readinessProbe"):
                self.assertEqual(container(docs, name)[field], container(ref, name)[field])
            def ports(items):
                return {p["name"]: p["port"] for p in manifest(items, "Service", name)["spec"]["ports"]}
            self.assertEqual(ports(docs), {k: v for k, v in ports(ref).items() if k != "debug"})
        expected = env(container(ref, "rate-limiter"))
        actual = env(container(docs, "rate-limiter"))
        for field in ("REDIS_DB", "REDIS_URL", "REDIS_SOCKET_TYPE", "RL_PORT_GRPC", "READY_PORT_HTTP"):
            self.assertEqual(actual[field], expected[field])
        self.assertEqual(actual["REDIS_PASSWORD"], env(container(docs, "ext-cache"))["REDIS_PASSWORD"])
        self.assertEqual(set(manifest(docs, "Secret", "rate-limiter-identity")["data"]),
                         {"ca.crt", "tls.crt", "tls.key", "signing-key"})
        self.assertEqual(manifest(docs, "NetworkPolicy", "ext-cache")["spec"]["ingress"][0]["from"],
                         [{"podSelector": {"matchLabels": {"app": "rate-limiter"}}}])
        sa = "rate-limiter-agentgateway-system"
        self.assertEqual({r["resources"][0]: r["verbs"] for r in manifest(docs, "ClusterRole", sa)["rules"]}, {
            "enterpriseagentgatewaybudgets": ["list", "watch"], "ratelimitconfigs": ["list", "watch"],
            "ratelimitconfigs/status": ["update"]})
        self.assertEqual(manifest(docs, "Role", sa)["rules"][0]["resourceNames"],
                         ["agentgateway-enterprise-budget-dimensions"])

    def test_upgrade_from_legacy_values(self):
        docs = render(CHART, "--set", "rateLimiter=null,extCache=null,extensionDeployer=null")
        self.assertFalse(any(d["metadata"]["name"] in ("ext-cache", "rate-limiter") for d in docs))

    def test_controller_delivery(self):
        apis = sum((["--api-versions", "enterpriseagentgateway.solo.io/v1alpha1/EnterpriseAgentgateway" + kind]
                    for kind in ("Budget", "Policy")), [])
        all_apis = apis + ["--api-versions", "ratelimit.solo.io/v1alpha1/RateLimitConfig"]
        pg = ["--set", "budgets.backend=postgres,database.url.secretName=db,database.url.secretKey=url"]
        for args, active in [(apis, False), (all_apis, True), (all_apis + pg, True)]:
            docs = render(CHART, *LOCAL, *args)
            pod = next(d["spec"]["template"]["spec"] for d in docs if d["kind"] == "Deployment"
                       and d["spec"]["template"]["spec"]["containers"][0]["name"] == "controller")
            self.assertEqual(env(pod["containers"][0]).get("AGW_RLS_PORT"), "8083" if active else None)
            if args == all_apis + pg:
                self.assertNotIn("AGW_RATE_LIMIT_API", env(pod["containers"][0]))
                self.assertNotIn("AGW_ENABLE_RLS_BUDGETS", env(pod["containers"][0]))
                self.assertFalse(any("ratelimitconfigs" in rule.get("resources", [])
                                     for d in docs if d["kind"] == "ClusterRole" and "rate-limiter" not in d["metadata"]["name"]
                                     for rule in d.get("rules", [])))
            keys = [item["key"] for v in pod.get("volumes", []) if v["name"] == "budget-rls"
                    for item in v["secret"]["items"]]
            self.assertEqual(keys, ["ca.crt", "signing-key"] if active else [])
        with self.assertRaises(subprocess.CalledProcessError):
            render(CHART, *LOCAL, *all_apis, "--set", "controller.xds.mode=either")

    def test_cache_port(self):
        docs = render(CHART, *LOCAL, "--set", "rateLimiter.redis.service.port=6380,extCache.service.port=6380")
        cache = container(docs, "ext-cache")
        self.assertEqual(env(cache)["REDIS_PORT"], "6380")
        self.assertEqual(cache["readinessProbe"]["tcpSocket"]["port"], 6380)
        self.assertEqual(manifest(docs, "Service", "ext-cache")["spec"]["ports"][0]["port"], 6380)
        self.assertEqual(env(container(docs, "rate-limiter"))["REDIS_URL"], "ext-cache:6380")

    def test_external(self):
        docs = render(CHART, "--set", EXTERNAL + ",rateLimiter.redis.external.db=3,"
                      "rateLimiter.redis.auth.enabled=true,rateLimiter.redis.auth.secretName=auth,"
                      "rateLimiter.redis.auth.usernameKey=u,rateLimiter.redis.certs.enabled=true,"
                      "rateLimiter.redis.certs.secretName=redis-ca,rateLimiter.redis.certs.caCert=ca.pem")
        actual = env(container(docs, "rate-limiter"))
        self.assertEqual(actual["REDIS_URL"], "managed:6380")
        self.assertEqual(actual["REDIS_DB"], "3")
        self.assertEqual(actual["REDIS_PASSWORD"], {"secretKeyRef": {"name": "auth", "key": "password"}})
        self.assertEqual(actual["REDIS_USER"]["secretKeyRef"]["key"], "u")
        self.assertEqual(actual["REDIS_CA_CERT"], "/etc/redis/ca.crt")
        self.assertFalse(any(d["metadata"]["name"].startswith("ext-cache") for d in docs))

    def test_invalid(self):
        for config in ("extCache.enabled=true", "extensionDeployer.enabled=false,rateLimiter.enabled=true",
                       EXTERNAL + ",rateLimiter.redis.auth.enabled=true", EXTERNAL + ",rateLimiter.watchNamespace=x",
                       EXTERNAL.replace("managed", "user:passwd@managed"), EXTERNAL + ",rateLimiter.redis.clustered=true",
                       EXTERNAL.replace("6380", "65536"), EXTERNAL.replace("6380", "0"),
                       EXTERNAL.replace("external.url=managed:6380", "service.name=user:passwd@managed"),
                       EXTERNAL.replace("external.url=managed:6380", "service.name=managed,rateLimiter.redis.service.port=0")):
            with self.subTest(config=config), self.assertRaises(subprocess.CalledProcessError):
                render(CHART, "--set", config)

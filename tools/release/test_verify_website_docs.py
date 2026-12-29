import copy
import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("verify_website_docs", Path(__file__).with_name("verify_website_docs.py"))
docs = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(docs)


class WebsiteDocsTests(unittest.TestCase):
    def setUp(self):
        self.version = "v1.2.3"
        self.commit = "a" * 40
        self.manifest = b'[{"id":"chat"}]\n'
        digest = hashlib.sha256(self.manifest).hexdigest()
        self.files = {
            "src/config/distribution.ts": f"version: '{self.version}',\nreleaseCommit: '{self.commit}',".encode(),
            "src/data/contracts.meta.json": json.dumps(dict(source_ref=self.version, source_commit=self.commit, sha256=digest, source_sha256=digest)).encode(),
            "src/data/endpoint-manifests.json": self.manifest,
            "src/data/served-profile-state.json": json.dumps(dict(source_commit=self.commit)).encode(),
        }
        for path in docs.ENTRY_POINTS:
            source = f"---\nsourceRevision: {self.commit}\ntranslatedFromRevision: {self.commit}\nverifiedAgainst: {{ release: {self.version}, commit: {self.commit} }}\n---\nCurrent {self.version}\n"
            if path.endswith("quickstart-install.md"):
                source += f"```bash\nVERSION={self.version}\n```\n"
            self.files[path] = source.encode()

    def validate(self, files):
        return docs.validate_candidate(files, self.manifest, self.version, self.commit)

    def test_matching_release_and_bilingual_candidate(self):
        self.assertEqual(self.validate(self.files)["result"], "verified")

    def test_candidate_uses_pinned_monorepo_project(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            docs.git(repo, "init", "-q")
            for name, body in self.files.items():
                path = repo / "projects/halro/website" / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(body)
            docs.git(repo, "add", "projects")
            docs.git(repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid",
                     "commit", "-qm", "website fixture")
            sha = docs.git(repo, "rev-parse", "HEAD").decode().strip()
            args = SimpleNamespace(version=self.version, commit=self.commit,
                                   website_dir=repo, website_commit=sha)
            original = docs.git

            def read(root, *cmd):
                if root == docs.ROOT:
                    self.assertEqual(cmd, ("show", f"{self.commit}:docs/compatibility/endpoint-manifests.json"))
                    return self.manifest
                return original(root, *cmd)

            with patch.object(docs, "git", read):
                result = docs.candidate(args)
                self.assertEqual(result["website_commit"], sha)
                self.assertEqual(result["website_path"], "projects/halro/website")
                args.website_commit = "b" * 40
                with self.assertRaisesRegex(ValueError, "immutable commit"):
                    docs.candidate(args)

    def test_identity_requires_immutable_commit_and_version(self):
        for version, commit in (("latest", self.commit), (self.version, "main"), ("v1.2.3;bad", self.commit)):
            with self.assertRaises(ValueError):
                docs.identity(version, commit)
        docs.identity("v1.2.3-rc.1", self.commit)

    def test_package_only_bump_or_manifest_drift_is_rejected(self):
        mutations = {
            "src/config/distribution.ts": b"version: 'v1.2.2'",
            "src/data/contracts.meta.json": b'{}',
            "src/data/endpoint-manifests.json": b'[]',
            "src/data/served-profile-state.json": b'{}',
        }
        for path, replacement in mutations.items():
            with self.subTest(path=path):
                files = {**self.files, path: replacement}
                with self.assertRaises(ValueError):
                    self.validate(files)

    def test_correct_manifest_with_stale_digest_is_rejected(self):
        files = copy.deepcopy(self.files)
        meta = json.loads(files["src/data/contracts.meta.json"])
        meta["sha256"] = "0" * 64
        files["src/data/contracts.meta.json"] = json.dumps(meta).encode()
        with self.assertRaisesRegex(ValueError, "digest"):
            self.validate(files)

    def test_each_locale_and_entry_point_is_required(self):
        for path in docs.ENTRY_POINTS:
            with self.subTest(path=path):
                files = {**self.files, path: self.files[path].replace(b"sourceRevision: a", b"sourceRevision: b")}
                with self.assertRaisesRegex(ValueError, "review"):
                    self.validate(files)

    def test_old_install_pin_cannot_hide_behind_new_version_banner(self):
        path = docs.ENTRY_POINTS[1]
        for pin in (b"VERSION=v1.2.2", b"ghcr.io/akz142857/halro:v1.2.2"):
            files = {**self.files, path: self.files[path].replace(b"VERSION=v1.2.3", pin)}
            with self.assertRaisesRegex(ValueError, "stale installation"):
                self.validate(files)

    def test_landing_pages_still_reject_stale_examples_and_longer_versions(self):
        for path in docs.ENTRY_POINTS[::2]:
            for body in (b"Current v1.2.3\n`VERSION=v1.2.2`", b"Current v1.2.30",
                         b"Current v1.2.3\nghcr.io/akz142857/halro:v1.2.2"):
                with self.subTest(path=path, body=body):
                    source = self.files[path].replace(b"Current v1.2.3", body)
                    with self.assertRaises(ValueError):
                        self.validate({**self.files, path: source})

    def test_english_review_cannot_lag_source(self):
        path = docs.ENTRY_POINTS[2]
        files = {**self.files, path: self.files[path].replace(b"translatedFromRevision: a", b"translatedFromRevision: b")}
        with self.assertRaisesRegex(ValueError, "translation"):
            self.validate(files)

    def test_candidate_checks_every_install_command_in_both_languages(self):
        for path in docs.ENTRY_POINTS[1::2]:
            for bad in ('VERSION="v1.2.2"', "export VERSION='v1.2.2'", "VERSION=latest",
                        "VERSION=$TAG", "VERSION=v1.2.30", 'VERSION="v1.2.3"extra', "VERSION=v1.2.3#old",
                        "VERSION=v1.2.3; export VERSION='v1.2.2'", "VERSION=latest && echo done",
                        "declare -x VERSION=v1.2.2", "VERSION+=-old", '"VERSION=v1.2.3"',
                        "image: ghcr.io/akz142857/halro:v1.2.3-rc.1"):
                with self.subTest(path=path, command=bad):
                    source = self.files[path] + f"~~~sh\n{bad}\n~~~\n".encode()
                    with self.assertRaisesRegex(ValueError, "installation"):
                        self.validate({**self.files, path: source})
            for decoy in ("VERSION=v1.2.3", "```sh\n# VERSION=v1.2.3\n```", "```sh\necho 'VERSION=v1.2.3'\n```",
                          "<!--\n```sh\nVERSION=v1.2.3\n```\n-->", "```text\nVERSION=v1.2.3\n```"):
                with self.subTest(path=path, decoy=decoy):
                    source = self.files[path].split(b"```", 1)[0] + decoy.encode()
                    with self.assertRaisesRegex(ValueError, "installation"):
                        self.validate({**self.files, path: source})

    def test_nested_shell_and_yaml_examples_are_checked(self):
        for path in docs.ENTRY_POINTS[1::2]:
            for opening, line in (("bash", "VERSION=v1.2.2"), ("yaml", "image: ghcr.io/akz142857/halro:latest")):
                with self.subTest(path=path, opening=opening):
                    source = self.files[path] + f"1. Install\n\n    ```{opening}\n    {line}\n    ```\n".encode()
                    with self.assertRaisesRegex(ValueError, "stale installation"):
                        self.validate({**self.files, path: source})

    def pages(self):
        return {path: f"<pre><code>{terms[0]}</code></pre>" if "quickstart-install" in path else f"<p>{terms[0]}</p>"
                for path, terms in docs.public_expectations(self.version, self.commit).items()}

    def test_public_requires_exact_pins_even_beside_a_valid_command(self):
        for path in ("/docs/guides/quickstart-install/", "/en/docs/guides/quickstart-install/"):
            for bad in ('VERSION=&quot;v1.2.2&quot;', "VERSION=latest", "VERSION=v1.2.30",
                        "VERSION=v1.2.3-rc.1", "image: ghcr.io/akz142857/halro:latest"):
                with self.subTest(path=path, command=bad):
                    pages = self.pages()
                    pages[path] += f"<pre><code><span>{bad}</span></code></pre>"
                    self.assertEqual(len(docs.check_public(self.version, self.commit, pages.__getitem__)), 1)
            for decoy in ("<p>VERSION=v1.2.3</p>", "<pre>VERSION=v1.2.30</pre>", "<script>VERSION=v1.2.3</script>",
                          "<p>Use <code>VERSION=v1.2.3</code></p><pre>echo hi</pre>",
                          '<pre data-language="text"><code>VERSION=v1.2.3</code></pre>',
                          '<pre><code class="language-ini">VERSION=v1.2.3</code></pre>'):
                pages = self.pages()
                pages[path] = decoy
                self.assertEqual(len(docs.check_public(self.version, self.commit, pages.__getitem__)), 1)

    def test_quoted_prerelease_pins_and_split_highlighting(self):
        self.version = "v1.2.3-rc.1"
        files = {path: body.replace(b"v1.2.3", self.version.encode()) for path, body in self.files.items()}
        pages = self.pages()
        for path, quote in zip(docs.ENTRY_POINTS[1::2], ("'", '"')):
            files[path] = files[path].replace(b"VERSION=v1.2.3-rc.1", f"export VERSION={quote}{self.version}{quote}".encode())
            files[path] += b"\nPrevious release v1.2.2\n"
        self.validate(files)
        for path in pages:
            if "quickstart-install" in path:
                pages[path] = ('<pre><code><div class="ec-line"><span>VERSION</span><span>=</span>'
                               '<span>&quot;v1.2.</span><span>3-rc.1&quot;</span></div>'
                               '<div class="ec-line">ARTIFACT=halro.tar.gz</div></code></pre>')
        self.assertEqual(docs.check_public(self.version, self.commit, pages.__getitem__), [])

    def test_public_current_content_is_accepted(self):
        pages = self.pages()
        pages["/docs/guides/quickstart-install/"] = "<code>VERSION=<span>v1.2.3</span></code>"
        self.assertEqual(docs.check_public(self.version, self.commit, pages.__getitem__), [])

    def test_old_body_with_current_header_is_not_accepted(self):
        pages = self.pages()
        pages["/docs/"] = "<header>v1.2.3</header><p>v0.9.1 正式文档</p>"
        self.assertTrue(docs.check_public(self.version, self.commit, pages.__getitem__))

    def test_same_version_api_from_wrong_commit_is_not_accepted(self):
        pages = self.pages()
        pages["/en/docs/api/chat-completions/"] = "v1.2.3 bbbbbbbbbbbb"
        self.assertTrue(docs.check_public(self.version, self.commit, pages.__getitem__))

    def test_hidden_markers_and_network_errors_are_not_success(self):
        pages = self.pages()
        pages["/en/docs/"] = "<script>v1.2.3 documentation</script>old content"
        self.assertTrue(docs.check_public(self.version, self.commit, pages.__getitem__))
        def unavailable(_):
            raise TimeoutError("connection timeout")
        self.assertEqual(len(docs.check_public(self.version, self.commit, unavailable)), 6)


if __name__ == "__main__":
    unittest.main()

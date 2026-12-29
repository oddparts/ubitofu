"""The Python and OpenTofu versions the workflows install stay supported.

Python versions come only from requires-python, so Renovate can widen the
range without touching a workflow. The forge's jobs take OpenTofu from
ci/install-tofu.sh and never run setup-opentofu; a version bump there only
fails on GitHub, which gates no merge, so it is checked here.
"""

from __future__ import annotations

import re
from pathlib import Path

import yaml

REPOSITORY = Path(__file__).resolve().parents[1]
WORKFLOWS = sorted((REPOSITORY / ".github" / "workflows").glob("*.yml"))


def _steps(workflow: dict) -> list[tuple[dict, dict]]:
    """Each step with the job that runs it."""
    return [
        (job, step)
        for job in workflow.get("jobs", {}).values()
        for step in job.get("steps", [])
    ]


def _matrix_values(job: dict, key: str) -> list[str]:
    """The literal values of one matrix key; values another job computes are skipped."""
    matrix = job.get("strategy", {}).get("matrix", {})
    values = matrix.get(key, [])
    values = list(values) if isinstance(values, list) else []
    values.extend(entry[key] for entry in matrix.get("include", []) if key in entry)
    return [str(value) for value in values if "${{" not in str(value)]


def _setup_inputs(action: str, key: str) -> list[str]:
    """Every literal value of one input across the workflows' setup steps."""
    values = []
    for path in WORKFLOWS:
        for job, step in _steps(yaml.safe_load(path.read_text())):
            if not str(step.get("uses", "")).startswith(action + "@"):
                continue
            if key not in step.get("with", {}):
                continue
            value = str(step["with"][key])
            matrix_key = re.fullmatch(r"\$\{\{\s*matrix\.(\w+)\s*\}\}", value)
            if matrix_key:
                values.extend(_matrix_values(job, matrix_key.group(1)))
            else:
                values.append(value)
    return values


def test_workflows_name_no_python_version() -> None:
    """Catches a literal version Renovate would never move past requires-python."""
    literals = _setup_inputs("actions/setup-python", "python-version")
    for path in WORKFLOWS:
        literals += re.findall(r"--python\s+[\"']?(3\.\d+)", path.read_text())

    assert literals == []


def test_workflows_install_the_opentofu_the_forge_tests() -> None:
    installer = (REPOSITORY / "ci" / "install-tofu.sh").read_text()
    [pinned] = re.findall(r'^TOFU_VERSION="([^"]+)"$', installer, re.MULTILINE)
    installed = _setup_inputs("opentofu/setup-opentofu", "tofu_version")

    assert installed
    assert {v.removeprefix("v") for v in installed} == {pinned}


def test_the_release_workflow_pins_actions_to_commits() -> None:
    actions = re.findall(r"uses: (\S+)", (REPOSITORY / ".github/workflows/release.yml").read_text())

    assert actions
    assert [a for a in actions if not re.search(r"@[0-9a-f]{40}$", a)] == []


def test_reusable_workflows_declare_only_what_forgejo_accepts() -> None:
    """Forgejo marks every push failed while a file has another key here."""
    for path in WORKFLOWS:
        # YAML 1.1 reads the key `on` as true.
        call = yaml.safe_load(path.read_text()).get(True)
        call = call.get("workflow_call") if isinstance(call, dict) else None

        assert set(call or {}) <= {"inputs", "outputs"}, path.name

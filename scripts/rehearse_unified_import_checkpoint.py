"""Resume the synthetic unified-import rehearsal from an explicitly saved checkpoint."""

from copy import deepcopy
from dataclasses import asdict
from hashlib import sha256
import json
from os import fsync, link
from pathlib import Path
import re
from tempfile import NamedTemporaryFile

from plan_meal_return import MEAL_UUID
from rehearse_unified_import import (
    RehearsalError,
    finish_rehearsal,
    read_checkpoint,
    start_rehearsal,
    target_id,
    validate_plan,
)


CHECKPOINT_VERSION = 1
DIGEST = re.compile(r"[0-9a-f]{64}")
DIGEST_FIELDS = {"export_sha256", "plan_sha256", "snapshot_sha256", "first_sha256", "hidden_sha256"}
ID_FIELDS = {"receiver_id", "first_id", "hidden_id"}


def json_bytes(value):
    return json.dumps(value, allow_nan=False, sort_keys=True, separators=(",", ":")).encode("ascii")


def fingerprint(value):
    return sha256(json_bytes(value)).hexdigest()


def export_fingerprint(payload):
    if not isinstance(payload, bytes):
        raise RehearsalError("Экспорт должен быть передан как неизменяемые байты.")
    return sha256(payload).hexdigest()


def plan_fingerprint(plan):
    original = asdict(plan["original"])
    original["data"] = sha256(original["data"]).hexdigest()
    return fingerprint({**plan, "original": original})


def is_match(value, pattern):
    return isinstance(value, str) and pattern.fullmatch(value) is not None


def load_manifest(path):
    try:
        raw = path.read_bytes()
        candidate = json.loads(raw)
        valid = (
            isinstance(candidate, dict) and candidate.keys() == DIGEST_FIELDS | ID_FIELDS | {"version"}
            and type(candidate["version"]) is int and candidate["version"] == CHECKPOINT_VERSION
            and all(is_match(candidate[key], DIGEST) for key in DIGEST_FIELDS)
            and all(is_match(candidate[key], MEAL_UUID) for key in ID_FIELDS)
            and candidate["first_id"] != candidate["hidden_id"]
            and raw == json_bytes(candidate)
        )
    except (OSError, ValueError, RecursionError):
        valid = False
    if not valid:
        raise RehearsalError("Не удалось прочитать корректную контрольную точку.")
    return candidate


def read_receiver_id(receiver):
    identifier = receiver.receiver_id()
    if not is_match(identifier, MEAL_UUID):
        raise RehearsalError("Получатель должен вернуть UUID тестового хранилища.")
    return identifier


def save_checkpoint(path, payload, prepare, open_receiver):
    """Save a known stop point for a single synthetic writer after the first stage closes."""
    export_sha256 = export_fingerprint(payload)
    path = Path(path)
    if path.exists() or path.is_symlink():
        raise RehearsalError("Контрольная точка уже существует.")
    plan = deepcopy(prepare(payload))
    validate_plan(plan)
    manifest = {
        "version": CHECKPOINT_VERSION,
        "export_sha256": export_sha256,
        "plan_sha256": plan_fingerprint(plan),
    }

    with NamedTemporaryFile(dir=path.parent) as staged:
        with open_receiver(deepcopy(plan)) as receiver:
            receiver_id = read_receiver_id(receiver)
            first, hidden, checkpoint = start_rehearsal(receiver, plan)
        manifest.update(
            receiver_id=receiver_id,
            first_id=target_id(first["meal"]),
            hidden_id=target_id(hidden),
            first_sha256=fingerprint(first),
            hidden_sha256=fingerprint(hidden),
            snapshot_sha256=fingerprint(checkpoint),
        )
        staged.write(json_bytes(manifest))
        staged.flush()
        fsync(staged.fileno())
        link(staged.name, path)


def resume_checkpoint(path, payload, prepare, open_existing_receiver):
    """Resume a saved synthetic run after independently checking the existing receiver."""
    manifest = load_manifest(Path(path))
    if export_fingerprint(payload) != manifest["export_sha256"]:
        raise RehearsalError("Выгрузка отличается от сохранённой контрольной точки.")
    plan = deepcopy(prepare(payload))
    validate_plan(plan)
    if plan_fingerprint(plan) != manifest["plan_sha256"]:
        raise RehearsalError("Подготовлен другой общий план.")

    with open_existing_receiver(deepcopy(plan)) as receiver:
        if read_receiver_id(receiver) != manifest["receiver_id"]:
            raise RehearsalError("Открыт другой тестовый получатель.")
        first, hidden = receiver.read_receipts(manifest["first_id"], manifest["hidden_id"])
        if (fingerprint(first) != manifest["first_sha256"] or fingerprint(hidden) != manifest["hidden_sha256"]
                or target_id(first.get("meal") if isinstance(first, dict) else None) != manifest["first_id"]
                or target_id(hidden) != manifest["hidden_id"]):
            raise RehearsalError("Квитанции получателя отличаются от сохранённой контрольной точки.")
        checkpoint = read_checkpoint(receiver, plan, first, hidden)
        if fingerprint(checkpoint) != manifest["snapshot_sha256"]:
            raise RehearsalError("Состояние получателя на контрольной точке изменилось.")
        return finish_rehearsal(receiver, plan, first, hidden, checkpoint, lambda: prepare(payload))

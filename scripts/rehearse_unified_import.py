"""Rehearse applying one synthetic import plan with a caller-supplied receiver."""

from copy import deepcopy

from plan_meal_return import MEAL_UUID, same_json
from rehearse_attachment_import import Attachment


class RehearsalError(RuntimeError):
    """The synthetic plan or a receiver checkpoint could not be verified."""


def require_same(expected, observed, message):
    if not same_json(expected, observed):
        raise RehearsalError(message)


def validate_plan(plan):
    if not isinstance(plan, dict):
        raise RehearsalError("Нужен подготовленный общий план.")
    chains, history, original = (plan.get(key) for key in ("chains", "history", "original"))
    if not isinstance(chains, list) or len(chains) != 2 or not isinstance(history, dict):
        raise RehearsalError("Для прогона нужны две складские цепочки и история скрытого приёма.")

    source_ids = []
    for chain in chains:
        if (not isinstance(chain, dict) or not isinstance(chain.get("source"), dict)
                or not isinstance(chain.get("stock"), dict) or not isinstance(chain.get("commands"), dict)
                or not {"receipt", "meal", "debit", "meal_key"} <= chain["commands"].keys()):
            raise RehearsalError("Складская цепочка подготовлена не полностью.")
        source_ids.append(chain["source"].get("meal_id"))
    source_ids.append(history.get("source_record_id"))
    if any(not isinstance(value, str) or not value.strip() for value in source_ids) or len(set(source_ids)) != 3:
        raise RehearsalError("Нужны три разных исходных приёма.")

    revisions = history.get("revisions")
    if (not isinstance(revisions, list) or len(revisions) != 3
            or any(not isinstance(revision, dict) for revision in revisions)
            or not same_json([True, True, False], [revision.get("active") for revision in revisions])):
        raise RehearsalError("Нужны три версии истории с сохранённым скрытием приёма.")
    if (not isinstance(original, Attachment) or original.meal_source_id != source_ids[0]
            or not isinstance(original.source_id, str) or not original.source_id.strip()):
        raise RehearsalError("Оригинал должен ссылаться на приём первой складской цепочки.")


def target_id(receipt):
    identifier = receipt.get("id") if isinstance(receipt, dict) else None
    if not isinstance(identifier, str) or MEAL_UUID.fullmatch(identifier) is None:
        raise RehearsalError("Получатель должен вернуть UUID приёма.")
    return identifier


def read_checkpoint(receiver, plan, first, hidden):
    current = deepcopy(receiver.snapshot([deepcopy(first)], deepcopy(hidden), deepcopy(plan["history"])))
    if receiver.read_original(plan["original"], target_id(first["meal"])) is not None:
        raise RehearsalError("Оригинал появился на контрольной точке до записи файла.")
    return current


def start_rehearsal(receiver, plan):
    first = deepcopy(receiver.apply_chain(deepcopy(plan["chains"][0])))
    first_id = target_id(first.get("meal") if isinstance(first, dict) else None)
    hidden = deepcopy(receiver.apply_history(deepcopy(plan["history"])))
    if first_id == target_id(hidden):
        raise RehearsalError("Складской приём и скрытая история получили один UUID.")
    return first, hidden, read_checkpoint(receiver, plan, first, hidden)


def finish_rehearsal(receiver, plan, first, hidden, checkpoint, prepare):
    chains, history, original = (plan[key] for key in ("chains", "history", "original"))
    first_id = target_id(first["meal"])
    hidden_id = target_id(hidden)

    require_same(first, receiver.apply_chain(deepcopy(chains[0]), prior=deepcopy(first)),
                 "Повтор первой цепочки изменил квитанцию.")
    require_same(hidden, receiver.apply_history(deepcopy(history)), "Повтор изменил скрытую историю.")
    require_same(checkpoint, read_checkpoint(receiver, plan, first, hidden),
                 "Состояние получателя на контрольной точке изменилось.")

    second = deepcopy(receiver.apply_chain(deepcopy(chains[1])))
    second_id = target_id(second.get("meal") if isinstance(second, dict) else None)
    if second_id in (first_id, hidden_id):
        raise RehearsalError("Две исходные записи получили один UUID.")
    results = [first, second]
    stored = deepcopy(receiver.store_original(original, first_id))
    if not isinstance(stored, dict) or not stored:
        raise RehearsalError("Получатель не подтвердил запись оригинала.")
    require_same(stored, receiver.read_original(original, first_id), "Записанный оригинал не совпал при чтении.")
    final = deepcopy(receiver.snapshot(deepcopy(results), deepcopy(hidden), deepcopy(history)))

    require_same(plan, prepare(), "Перед полным повтором подготовлен другой общий план.")
    require_same(first, receiver.apply_chain(deepcopy(chains[0]), prior=deepcopy(first)),
                 "Полный повтор изменил квитанцию первой цепочки.")
    require_same(hidden, receiver.apply_history(deepcopy(history)), "Полный повтор изменил скрытую историю.")
    require_same(second, receiver.apply_chain(deepcopy(chains[1]), prior=deepcopy(second)),
                 "Полный повтор изменил квитанцию второй цепочки.")
    require_same(stored, receiver.store_original(original, first_id), "Полный повтор изменил запись оригинала.")
    require_same(stored, receiver.read_original(original, first_id), "После повтора оригинал изменился при чтении.")
    require_same(final, receiver.snapshot(deepcopy(results), deepcopy(hidden), deepcopy(history)),
                 "Полный повтор изменил итоговое состояние получателя.")
    return {"checkpoint": checkpoint, "final": final, "chains": results, "history": hidden, "original": stored}


def rehearse(prepare, open_receiver):
    """Prepare before opening the receiver, then check restart and exact replay."""
    plan = deepcopy(prepare())
    validate_plan(plan)

    with open_receiver(deepcopy(plan)) as receiver:
        first, hidden, checkpoint = start_rehearsal(receiver, plan)
        receiver.restart()
        require_same(checkpoint, read_checkpoint(receiver, plan, first, hidden),
                     "Состояние получателя на контрольной точке изменилось.")
        require_same(plan, prepare(), "После перезапуска подготовлен другой общий план.")
        return finish_rehearsal(receiver, plan, first, hidden, checkpoint, prepare)

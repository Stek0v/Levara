"""Calendar arithmetic for dated, scoped, single-message reader records."""
from datetime import date, timedelta
from functools import lru_cache
import re


_DIRECT = re.compile(r"^(?:(?:на |к )?(?:какую дату|какой (?:день|дате)|какое число)|какого числа|когда|"
                     r"(?:on |by )?(?:what|which) (?:date|day)|when)\b", re.I)
_DAYS = re.compile(r"^(?:сколько (?:полных |календарных )*дней|how many (?:full |calendar )*days)\b", re.I)
_EXPLICIT_END = re.compile(r"\b(?:(?:до|по|и) (?:сегодня|сегодняшнего дня|даты (?:моего|этого) вопроса)|"
                           r"(?:until|to|and) (?:today|(?:the date of )?(?:this|my) question))$", re.I)
_CLOCK = re.compile(r"\b\d{1,2}(?::\d{2}\b|\s*(?:am|pm)\b)", re.I)
_OTHER_DATE = re.compile(
    r"\b(?:mon|tues|wednes|thurs|fri|satur|sun)day\b|"
    r"\b(?:понедельник|вторник|сред[ау]|четверг|пятниц[ау]|суббот[ау]|воскресень[ея])\b|"
    r"\b(?:jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|"
    r"sept?(?:ember)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)\.?\s+\d{1,2}\b|"
    r"\b\d{1,2}(?:[./]\d{1,2}[./]\d{2,4}|\s+(?:января|февраля|марта|апреля|мая|июня|июля|"
    r"августа|сентября|октября|ноября|декабря|january|february|march|april|may|june|july|august|"
    r"september|october|november|december))\b", re.I)
_IGNORE = """what which when day days date on by in the a an was were is are has have did does do
of at for from to and how many calendar full separate since until between today this my question
happen take place user assistant
на к какого какую какой какое когда число числа день дня дней дату даты датой сколько полных
календарных прошло со с до от и во в у для по сегодняшнего сегодня этого моего вопроса я мы
пользователь ассистент"""
_OFFSETS = {
    "позавчера": -2, "вчера": -1, "сегодня": 0, "завтра": 1, "послезавтра": 2,
    "day before yesterday": -2, "yesterday": -1, "today": 0,
    "tomorrow": 1, "day after tomorrow": 2,
}
_NUMBERS = {"one": 1, "two": 2, "a": 1, "один": 1, "одну": 1, "два": 2, "две": 2}
_NUMBER = r"(?:\d{1,4}|one|two|a|один|одну|два|две)"
_UNIT = r"(?:days?|weeks?|день|дня|дней|неделю|недели|недель)"
_SHIFT = rf"(?:через |in ){_NUMBER} {_UNIT}|{_NUMBER} {_UNIT} (?:назад|ago)"
_TIME = re.compile(r"(?<![\w.,/+-])(?:" + "|".join(sorted(_OFFSETS, key=len, reverse=True)) + "|" +
                   _SHIFT + r"|\d{4}-\d\d-\d\d)\b", re.I)
_UNCERTAIN = re.compile(r"\b(?:не|если|может|возможно|наверное|думаю|ли|if|maybe|perhaps|might|"
                        r"not|never|guess|probably|unsure|could|about|almost|roughly|примерно|около)\b|n['’]t\b", re.I)


@lru_cache(maxsize=1)
def ignored_stems():
    from .dialogue_dev_reader import terms
    return set(terms(_IGNORE))


def event_day(text, written):
    matches = [m.group().casefold() for m in _TIME.finditer(text)]
    if len(matches) != 1:
        return None
    phrase = matches[0]
    try:
        if re.fullmatch(r"\d{4}-\d\d-\d\d", phrase):
            return date.fromisoformat(phrase)
        if phrase in _OFFSETS:
            offset = _OFFSETS[phrase]
        else:
            number = re.search(rf"\b({_NUMBER})\b", phrase)[1]
            offset = int(number) if number.isdigit() else _NUMBERS[number]
            if re.search(r"\b(?:недел|week)", phrase):
                offset *= 7
            if phrase.endswith(("назад", "ago")):
                offset = -offset
        return written + timedelta(days=offset)
    except (ValueError, OverflowError):
        return None


def resolve_date(packet):
    """Return a reader reply, or None for questions outside the supported calendar grammar."""
    from .dialogue_dev_reader import terms
    question = packet["question"].casefold().strip().split("?", 1)[0]
    since = re.search(r"\bsince (.+)$", question)
    elapsed = bool(_DAYS.match(question) and (_EXPLICIT_END.search(question) or
                   (since and not re.search(r"\b(?:until|to|between|through|before|after|and)\b", since[1]))))
    generic_when = bool(re.match(r"^(?:когда|when)\b", question))
    if re.search(r"\b(?:day of the week|день недели)\b", question):
        return None
    if not (elapsed or _DIRECT.match(question)):
        return None
    unknown = {"status": "unknown", "answer": None, "source_keys": [], "quotes": {}}
    subject_order = [word for word in terms(question) if word not in ignored_stems()]
    subject = set(subject_order)
    ordered = ((generic_when and len(subject_order) >= 3) or bool(re.search(r"\b(?:did|does|do)\b", question)))
    # In other word orders only enforce the order of multiple named participants.
    names = re.findall(r"\b[A-ZА-ЯЁ][a-zа-яё]+\b", packet["question"].split("?", 1)[0])
    participants = [word for word in terms(" ".join(names)) if word in subject]
    if not subject:
        return unknown
    try:
        asked = date.fromisoformat(packet["question_date"]) if packet.get("question_date") else None
    except ValueError:
        return unknown
    if elapsed and not asked:
        return unknown
    personal = re.search(r"\b(?:i|я|мы|we)\b", question)
    explicit_role = re.search(r"\b(user|assistant|пользователь|ассистент)\b", question)
    role = ({"пользователь": "user", "ассистент": "assistant"}.get(explicit_role[0], explicit_role[0])
            if explicit_role else "user" if personal else None)
    found = {}
    calendar_signal = False
    for record in packet["records"]:
        fields = re.fullmatch(r"(\d{4}-\d\d-\d\d)\n(user|assistant): (.+)", record["value"], re.S)
        if not fields or re.search(r"\n(?:user|assistant):", fields[3]):
            continue
        try:
            written = date.fromisoformat(fields[1])
        except ValueError:
            continue
        if asked and written > asked:
            continue
        for sentence in re.split(r"(?<=[.!?;])\s+|\n", fields[3]):
            for clause in re.split(r",|\s+(?:and|but|whereas|while|и|но|зато|а)\s+", sentence, flags=re.I):
                words = terms(clause)
                if _OTHER_DATE.search(clause) and subject.intersection(words):
                    return None
                if not subject <= set(words):
                    continue
                if generic_when and _CLOCK.search(clause):
                    return None
                calendar_signal |= bool(_TIME.search(clause))
                if (sentence.endswith("?") or _UNCERTAIN.search(sentence) or (role and fields[2] != role)
                        or (personal and not re.search(r"\b(?:i|we|я|мы)\b", clause, re.I))):
                    continue
                if re.search(r"\b(?:whether|when|когда)\b", clause, re.I):
                    continue
                sequence = subject_order if ordered else participants
                cursor = iter(words)
                if not all(word in cursor for word in sequence):
                    continue
                day = event_day(clause, written)
                if day is not None:
                    found.setdefault(day, record["key"])
    if len(found) != 1:
        return None if generic_when and not calendar_signal else unknown
    day, key = next(iter(found.items()))
    if elapsed and asked < day:
        return unknown
    answer = str((asked - day).days) if elapsed else day.isoformat()
    return {"status": "answer", "answer": answer, "source_keys": [key], "quotes": {}}

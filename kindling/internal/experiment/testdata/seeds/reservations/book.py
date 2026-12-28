import json
import os
import tempfile
from pathlib import Path


class Book:
    def __init__(self, directory):
        self.path = Path(directory) / "reservations.json"
        try:
            self.entries = json.loads(self.path.read_text(encoding="utf-8"))
        except FileNotFoundError:
            self.entries = {}

    def save(self):
        # Commands check the current entry before mutating it. A rename
        # publishes the entire transition for the next invocation.
        with tempfile.NamedTemporaryFile(
            mode="w", encoding="utf-8", dir=self.path.parent, delete=False
        ) as stream:
            temp = Path(stream.name)
            try:
                json.dump(self.entries, stream)
                stream.close()
                os.replace(temp, self.path)
            finally:
                temp.unlink(missing_ok=True)


def valid_id(value):
    return bool(value) and not any(char.isspace() for char in value)


def status(book, args):
    if len(args) != 1 or not valid_id(args[0]):
        return 2, "usage"
    entry = book.entries.get(args[0])
    if entry is None:
        return 0, "missing"
    return 0, f"{entry['state']} {entry['at']}"


commands = {"status": status}

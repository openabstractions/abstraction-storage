"""A store that takes bytes without moving its offset ends the upload as unavailable."""
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import abstraction.storage.content as wire  # noqa: E402
from abstraction.storage.content.client import OutcomeError, Writer  # noqa: E402

DIGEST = "sha256:" + "0" * 64
SIZE = 100


class StandStillStore:
    """Begins every upload, then answers each append without moving the offset."""

    def __init__(self, outcome, start=0, back=0):
        self.outcome, self.start, self.back, self.appends = outcome, start, back, 0

    def begin(self, request, digest, size):
        return wire.BeginResult(outcome=wire.BeginOutcome.STARTED, limit=0,
                                upload=wire.Upload(handle="h", digest=digest, size=size, received=self.start))

    def append(self, handle, offset, data):
        self.appends += 1
        return wire.AppendResult(outcome=self.outcome, received=offset - self.back)


class WriterProgressTest(unittest.TestCase):
    def test_no_progress_ends_the_upload_as_unavailable(self):
        for outcome in (wire.AppendOutcome.ACCEPTED, wire.AppendOutcome.OUT_OF_ORDER):
            store = StandStillStore(outcome)
            writer = Writer.__new__(Writer)
            writer._client = store
            with self.assertRaises(OutcomeError) as raised:
                writer.write("request-0123456789abcdef", DIGEST, b"x" * SIZE)
            self.assertEqual(raised.exception.outcome, "unavailable", outcome)
            self.assertEqual(store.appends, 1, outcome)

    def test_an_answer_that_moves_back_ends_the_upload_as_unavailable(self):
        store = StandStillStore(wire.AppendOutcome.OUT_OF_ORDER, start=50, back=40)
        writer = Writer.__new__(Writer)
        writer._client = store
        with self.assertRaises(OutcomeError) as raised:
            writer.write("request-0123456789abcdef", DIGEST, b"x" * SIZE)
        self.assertEqual(raised.exception.outcome, "unavailable")
        self.assertEqual(store.appends, 1)


if __name__ == "__main__":
    unittest.main()

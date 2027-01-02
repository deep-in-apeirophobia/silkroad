import unittest
from unittest.mock import patch

from infra.atproto import create_user


@patch.dict("os.environ", PDS_ADMIN_PASSWORD="test-admin")
class CreateUserTest(unittest.TestCase):
    @patch.object(create_user, "post")
    def test_one_invite_per_user(self, post):
        for name in ("alice", "bob"):
            public = {"handle": f"{name}.pds.atrin.dev", "did": f"did:plc:{name}"}
            post.side_effect = [{"code": name}, {**public, "accessJwt": "private"}]
            result = create_user.create_user(name, f"{name}@example.org", "test-password")
            self.assertEqual(public, result)
            invite, create = post.call_args_list
            self.assertEqual(invite.args, ("server.createInviteCode", {"useCount": 1}, "test-admin"))
            self.assertEqual(create.args, ("server.createAccount", {
                "handle": public["handle"], "email": f"{name}@example.org",
                "password": "test-password", "inviteCode": name,
            }))
            post.reset_mock()

    @patch.object(create_user, "post")
    def test_invalid_label_never_requests_an_invite(self, post):
        for name in ("", "a.b", "-a", "a-", "a" * 64):
            with self.assertRaises(ValueError):
                create_user.create_user(name, "user@example.org", "test-password")
        post.assert_not_called()

    @patch.object(create_user, "post")
    def test_failed_registration_revokes_invite(self, post):
        post.side_effect = [{"code": "unused"}, RuntimeError("taken"), {}]
        with self.assertRaisesRegex(RuntimeError, "taken"):
            create_user.create_user("alice", "user@example.org", "test-password")
        post.assert_called_with("admin.disableInviteCodes", {"codes": ["unused"]}, "test-admin")

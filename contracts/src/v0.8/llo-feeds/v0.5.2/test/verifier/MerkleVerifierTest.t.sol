// SPDX-License-Identifier: UNLICENSED
pragma solidity 0.8.19;

import {Common} from "../../../libraries/Common.sol";
import {Verifier} from "../../Verifier.sol";
import {BaseMerkleVerifierTest} from "./BaseMerkleVerifierTest.t.sol";

/// @notice Checks the verifier's root rebuild against the plain Solidity
/// reference in BaseMerkleVerifierTest. The verifier hashes nodes in
/// assembly, so every fuzz case signs the reference root and expects the
/// verifier to accept exactly that leaf and reject any change to it.
contract MerkleVerifierTest is BaseMerkleVerifierTest {
  /// @dev Limit on fuzzed leaf counts to keep runs fast. The edges up to
  /// MAX_MERKLE_LEAVES are covered by test_merkle_maxLeafCount.
  uint256 internal constant FUZZ_MAX_LEAVES = 4096;
  uint256 internal constant MAX_MERKLE_LEAVES = 16_384;

  // The tree and signing message match the golden vectors in
  // chainlink-data-streams llo/protocol/merkle_test.go, and every leaf of the
  // golden bundle verifies.

  function test_merkle_goldenVectors() public {
    bytes32 digest = bytes32(uint256(0x0009aa) << 232);
    uint32[5] memory channelIds = [uint32(1), 2, 7, 9, 10];
    uint32[5] memory formats = [uint32(1), 4, 7, 6, 4];
    bytes[5] memory reports = [bytes(hex"01"), hex"0202", hex"07", hex"", hex"74656e"];

    bytes32[] memory leaves = new bytes32[](5);
    for (uint256 i; i < 5; ++i) {
      leaves[i] = _leafHash(formats[i], channelIds[i], reports[i]);
    }
    assertEq(leaves[0], 0xc77f76bdb77a1e6a7145ea23d2f9309047f3020187de3013c01cee82bff6f057);
    assertEq(leaves[4], 0xcb05384430fa7e800cea5134251e599c40b4f2b52a46a5bccc70a21f69483a0b);

    (bytes32 root,) = _rootAndProof(leaves, 0);
    assertEq(root, 0xcee789eea2b2295270c2507936405a5dc9e3af1fcfc3c8c9cb605bae8e57b4e9);
    assertEq(_merkleMessage(digest, 42, 5, root), 0x82a749ca4b50caa0ea66a307bb3cffbc933bca6be71832179c775be8dee4ebac);

    address[] memory signers = new address[](4);
    for (uint256 i; i < signers.length; ++i) {
      signers[i] = vm.addr(i + 1);
    }
    s_verifier.setConfig(digest, signers, 1, new Common.AddressAndWeight[](0));

    for (uint32 i; i < 5; ++i) {
      (, bytes32[] memory proof) = _rootAndProof(leaves, i);
      MerklePayload memory p;
      p.reportContext = _merkleContext(digest, 42);
      p.report = reports[i];
      (p.rs, p.ss, p.rawVs) = _sign(_merkleMessage(digest, 42, 5, root), 2);
      p.leafCount = 5;
      p.leafIndex = i;
      p.channelId = channelIds[i];
      p.reportFormat = formats[i];
      p.proof = proof;
      assertEq(s_proxy.verify(_encode(p), ""), reports[i]);
    }
  }

  function test_merkle_maxLeafCount() public {
    uint256[3] memory indices = [uint256(0), MAX_MERKLE_LEAVES / 2 - 1, MAX_MERKLE_LEAVES - 1];
    for (uint256 i; i < indices.length; ++i) {
      MerklePayload memory p = _fuzzPayload(MAX_MERKLE_LEAVES, indices[i], i);
      assertEq(p.proof.length, 14);
      assertEq(s_proxy.verify(_encode(p), ""), p.report);
    }
  }

  function testFuzz_merkle_verifiesLeaf(
    uint256 leafCount,
    uint256 index,
    uint256 salt
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 1);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    assertEq(s_proxy.verify(_encode(p), ""), p.report);
  }

  function testFuzz_merkle_rejectsChangedProofHash(
    uint256 leafCount,
    uint256 index,
    uint256 salt,
    uint256 which,
    bytes32 delta
  ) public {
    vm.assume(delta != bytes32(0));
    (leafCount, index) = _boundShape(leafCount, index, 2);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    which = bound(which, 0, p.proof.length - 1);
    p.proof[which] ^= delta;
    _expectRejected(p, Verifier.BadVerification.selector);
  }

  function testFuzz_merkle_rejectsShortProof(
    uint256 leafCount,
    uint256 index,
    uint256 salt
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 2);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    bytes32[] memory proof = new bytes32[](p.proof.length - 1);
    for (uint256 i; i < proof.length; ++i) {
      proof[i] = p.proof[i];
    }
    p.proof = proof;
    _expectRejected(p, Verifier.BadMerkleReport.selector);
  }

  function testFuzz_merkle_rejectsLongProof(
    uint256 leafCount,
    uint256 index,
    uint256 salt,
    bytes32 extra
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 1);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    bytes32[] memory proof = new bytes32[](p.proof.length + 1);
    for (uint256 i; i < p.proof.length; ++i) {
      proof[i] = p.proof[i];
    }
    proof[p.proof.length] = extra;
    p.proof = proof;
    _expectRejected(p, Verifier.BadMerkleReport.selector);
  }

  function testFuzz_merkle_rejectsOtherIndex(
    uint256 leafCount,
    uint256 index,
    uint256 salt,
    uint256 other
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 2);
    other = bound(other, 0, leafCount - 1);
    vm.assume(other != index);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    p.leafIndex = uint32(other);
    // A proof of a different length fails the shape check, one of the same
    // length rebuilds a different root.
    _expectRejected(p, bytes4(0));
  }

  function testFuzz_merkle_rejectsOtherLeafCount(
    uint256 leafCount,
    uint256 index,
    uint256 salt,
    uint256 other
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 1);
    other = bound(other, index + 1, MAX_MERKLE_LEAVES);
    vm.assume(other != leafCount);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    p.leafCount = uint32(other);
    _expectRejected(p, bytes4(0));
  }

  function testFuzz_merkle_rejectsChangedLeaf(
    uint256 leafCount,
    uint256 index,
    uint256 salt,
    uint8 field
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 1);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    field = uint8(bound(field, 0, 2));
    if (field == 0) {
      p.report[0] ^= bytes1(0x01);
    } else if (field == 1) {
      p.channelId ^= 1;
    } else {
      p.reportFormat = p.reportFormat == 4 ? 7 : 4;
    }
    _expectRejected(p, Verifier.BadVerification.selector);
  }

  function testFuzz_merkle_rejectsOutOfRangeShape(
    uint256 leafCount,
    uint256 index,
    uint256 salt
  ) public {
    (leafCount, index) = _boundShape(leafCount, index, 1);
    MerklePayload memory p = _fuzzPayload(leafCount, index, salt);
    uint32 signedCount = p.leafCount;

    p.leafIndex = signedCount;
    _expectRejected(p, Verifier.BadMerkleReport.selector);

    p.leafIndex = uint32(index);
    p.leafCount = 0;
    _expectRejected(p, Verifier.BadMerkleReport.selector);

    p.leafCount = uint32(MAX_MERKLE_LEAVES + 1);
    _expectRejected(p, Verifier.BadMerkleReport.selector);
  }

  // verifyBulk over every leaf of one bundle. Seven leaves, so leaf 6 is
  // promoted at the first two levels.

  function test_merkle_verifyBulkEveryLeaf() public {
    uint32 leafCount = 7;
    uint32[4] memory formats = [uint32(1), 4, 6, 7];
    bytes32[] memory leaves = new bytes32[](leafCount);
    for (uint32 i; i < leafCount; ++i) {
      leaves[i] = _leafHash(formats[i % 4], CHANNEL_ID + i, _report(i));
    }
    (bytes32 root,) = _rootAndProof(leaves, 0);
    bytes32 digest = _digest("v0.5.2", 1);

    bytes[] memory payloads = new bytes[](leafCount);
    for (uint32 i; i < leafCount; ++i) {
      MerklePayload memory p;
      p.reportContext = _merkleContext(digest, SEQ_NR);
      p.report = _report(i);
      (p.rs, p.ss, p.rawVs) = _sign(_merkleMessage(digest, SEQ_NR, leafCount, root), 2);
      p.leafCount = leafCount;
      p.leafIndex = i;
      p.channelId = CHANNEL_ID + i;
      p.reportFormat = formats[i % 4];
      (, p.proof) = _rootAndProof(leaves, i);
      payloads[i] = _encode(p);
    }

    bytes[] memory reports = s_proxy.verifyBulk(payloads, "");
    assertEq(reports.length, leafCount);
    for (uint32 i; i < leafCount; ++i) {
      assertEq(reports[i], _report(i));
    }
  }

  // The signing message binds the round and the DON.

  function test_merkle_rejectsChangedSeqNr() public {
    MerklePayload memory p = _fuzzPayload(5, 1, 0);
    p.reportContext = _merkleContext(p.reportContext[0], SEQ_NR + 1);
    _expectRejected(p, Verifier.BadVerification.selector);
  }

  function test_merkle_rejectsOtherDigest() public {
    // A second digest on the same verifier with the same signers.
    bytes32 other = _digest("v0.5.2 other", 1);
    address[] memory signers = new address[](4);
    for (uint256 i; i < signers.length; ++i) {
      signers[i] = vm.addr(i + 1);
    }
    s_verifier.setConfig(other, signers, 1, new Common.AddressAndWeight[](0));

    MerklePayload memory p = _fuzzPayload(5, 1, 0);
    p.reportContext[0] = other;
    _expectRejected(p, Verifier.BadVerification.selector);
  }

  // A report context has exactly one valid encoding.

  function testFuzz_merkle_rejectsNonzeroPadding(
    uint256 byteIndex,
    uint8 value
  ) public {
    vm.assume(value != 0);
    byteIndex = bound(byteIndex, 13, 23);
    MerklePayload memory p = _fuzzPayload(5, 1, 0);
    p.reportContext[1] |= bytes32(uint256(value) << (8 * (31 - byteIndex)));
    _expectRejected(p, Verifier.BadMerkleReport.selector);
  }

  function testFuzz_merkle_rejectsNonzeroExtraHash(
    bytes32 extraHash
  ) public {
    vm.assume(extraHash != bytes32(0));
    MerklePayload memory p = _fuzzPayload(5, 1, 0);
    p.reportContext[2] = extraHash;
    _expectRejected(p, Verifier.BadMerkleReport.selector);
  }

  // Head slots the verifier reads from calldata.

  function testFuzz_merkle_rejectsNonMemberFormat(
    uint32 format
  ) public {
    vm.assume(format != 1 && format != 4 && format != 6 && format != 7);
    MerklePayload memory p = _fuzzPayload(5, 1, 0);
    p.reportFormat = format;
    _expectRejected(p, Verifier.BadMerkleReport.selector);
  }

  function testFuzz_merkle_rejectsChannelIdAboveUint32(
    uint256 channelId
  ) public {
    channelId = bound(channelId, uint256(type(uint32).max) + 1, type(uint256).max);
    bytes memory payload = _encode(_fuzzPayload(5, 1, 0));
    _setWord(payload, 288, bytes32(channelId));
    _expectRejectedRaw(payload, Verifier.BadMerkleReport.selector);
  }

  function testFuzz_merkle_rejectsProofOffsetPastPayload(
    uint256 offset
  ) public {
    bytes memory payload = _encode(_fuzzPayload(5, 1, 0));
    offset = bound(offset, payload.length - 31, type(uint256).max);
    _setWord(payload, 352, bytes32(offset));
    _expectRejectedRaw(payload, Verifier.BadMerkleReport.selector);
  }

  function testFuzz_merkle_rejectsProofLengthPastPayload(
    uint256 length
  ) public {
    bytes memory payload = _encode(_fuzzPayload(5, 1, 0));
    uint256 proofOffset = uint256(_word(payload, 352));
    // The proof sits at the end of the payload, so any longer length overruns it.
    uint256 available = (payload.length - proofOffset - 32) / 32;
    length = bound(length, available + 1, type(uint256).max);
    _setWord(payload, proofOffset, bytes32(length));
    _expectRejectedRaw(payload, Verifier.BadMerkleReport.selector);
  }

  // Signatures follow the v0.5.1 rules.

  function test_merkle_rejectsFSignatures() public {
    (MerklePayload memory p, bytes32 root) = _payloadFor(_digest("v0.5.2", 1), 5, 1, 0);
    (p.rs, p.ss, p.rawVs) = _sign(_merkleMessage(p.reportContext[0], SEQ_NR, 5, root), 1);
    bytes memory payload = _encode(p);
    vm.expectRevert(abi.encodeWithSelector(Verifier.IncorrectSignatureCount.selector, 1, 2));
    s_proxy.verify(payload, "");
  }

  function test_merkle_rejectsDuplicateSigner() public {
    (MerklePayload memory p, bytes32 root) = _payloadFor(_digest("v0.5.2", 1), 5, 1, 0);
    (bytes32[] memory rs, bytes32[] memory ss, bytes32 rawVs) =
      _sign(_merkleMessage(p.reportContext[0], SEQ_NR, 5, root), 1);
    p.rs[1] = rs[0];
    p.ss[1] = ss[0];
    p.rawVs = rawVs | (rawVs >> 8);
    _expectRejected(p, Verifier.BadVerification.selector);
  }

  // Both payload kinds verify under one config digest, and the deployed
  // verifier rejects a Merkle payload.

  function test_merkle_bothPayloadKindsUnderOneDigest() public {
    bytes32 digest = _digest("v0.5.2", 1);
    assertEq(s_proxy.verify(_legacyPayload(digest, _report(3), 2), ""), _report(3));
    MerklePayload memory p = _fuzzPayload(5, 1, 0);
    assertEq(s_proxy.verify(_encode(p), ""), p.report);
  }

  function test_merkle_rejectedByLegacyVerifier() public {
    (MerklePayload memory p,) = _payloadFor(_digest("v0.5.1", 1), 5, 1, 0);
    _expectRejected(p, Verifier.BadVerification.selector);
  }

  /// @dev Bounds a leaf count to [minLeaves, FUZZ_MAX_LEAVES] and an index into it
  function _boundShape(
    uint256 leafCount,
    uint256 index,
    uint256 minLeaves
  ) internal pure returns (uint256, uint256) {
    leafCount = bound(leafCount, minLeaves, FUZZ_MAX_LEAVES);
    return (leafCount, bound(index, 0, leafCount - 1));
  }

  /// @dev A signed payload for leaf index of a bundle of leafCount leaves.
  /// The other leaves, the channel, the format and the report derive from salt.
  function _fuzzPayload(
    uint256 leafCount,
    uint256 index,
    uint256 salt
  ) internal pure returns (MerklePayload memory p) {
    (p,) = _payloadFor(_digest("v0.5.2", 1), leafCount, index, salt);
  }

  /// @dev As _fuzzPayload, signed by two signers for digest at SEQ_NR. Also
  /// returns the bundle root, for tests that sign it again.
  function _payloadFor(
    bytes32 digest,
    uint256 leafCount,
    uint256 index,
    uint256 salt
  ) internal pure returns (MerklePayload memory p, bytes32 root) {
    uint32[4] memory formats = [uint32(1), 4, 6, 7];
    p.report = abi.encodePacked(_report(salt), new bytes(salt % 33));
    p.channelId = uint32(uint256(keccak256(abi.encode("channel", salt))));
    p.reportFormat = formats[salt % 4];

    bytes32[] memory leaves = new bytes32[](leafCount);
    for (uint256 i; i < leafCount; ++i) {
      leaves[i] = keccak256(abi.encode("leaf", salt, i));
    }
    leaves[index] = _leafHash(p.reportFormat, p.channelId, p.report);

    (root, p.proof) = _rootAndProof(leaves, index);
    p.reportContext = _merkleContext(digest, SEQ_NR);
    (p.rs, p.ss, p.rawVs) = _sign(_merkleMessage(digest, SEQ_NR, uint32(leafCount), root), 2);
    p.leafCount = uint32(leafCount);
    p.leafIndex = uint32(index);
  }

  function _word(
    bytes memory b,
    uint256 offset
  ) internal pure returns (bytes32 w) {
    assembly {
      w := mload(add(add(b, 32), offset))
    }
  }

  function _setWord(
    bytes memory b,
    uint256 offset,
    bytes32 w
  ) internal pure {
    assembly {
      mstore(add(add(b, 32), offset), w)
    }
  }

  function _expectRejectedRaw(
    bytes memory payload,
    bytes4 selector
  ) internal {
    vm.expectRevert(selector);
    s_proxy.verify(payload, "");
  }

  /// @dev Expects verification to revert, with selector unless it is zero
  function _expectRejected(
    MerklePayload memory p,
    bytes4 selector
  ) internal {
    bytes memory payload = _encode(p);
    if (selector == bytes4(0)) {
      vm.expectRevert();
    } else {
      vm.expectRevert(selector);
    }
    s_proxy.verify(payload, "");
  }
}

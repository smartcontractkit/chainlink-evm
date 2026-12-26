// SPDX-License-Identifier: UNLICENSED
pragma solidity 0.8.19;

import {AccessControllerInterface} from "../../../../shared/interfaces/AccessControllerInterface.sol";
import {Common} from "../../../libraries/Common.sol";
import {Verifier as LegacyVerifier} from "../../../v0.5.1/Verifier.sol";
import {VerifierProxy} from "../../../v0.5.1/VerifierProxy.sol";
import {Verifier} from "../../Verifier.sol";
import {Test} from "forge-std/Test.sol";

/// @notice Shared setup for Merkle verifier tests: a proxy with the v0.5.1
/// verifier and the v0.5.2 verifier, configured at f=1 and f=5, and a plain
/// Solidity reference of the tree, payload and signing message. The reference
/// follows llo/protocol/merkle.go in chainlink-data-streams.
contract BaseMerkleVerifierTest is Test {
  bytes13 internal constant MERKLE_TAG = "LLO_MERKLE_V1";
  uint32 internal constant FAMILY_EVM_MERKLE = 9;
  uint32 internal constant FORMAT_EVM_ABI_ENCODE_UNPACKED = 4;
  uint32 internal constant CHANNEL_ID = 7;
  uint64 internal constant SEQ_NR = 42;

  struct MerklePayload {
    bytes32[3] reportContext;
    bytes report;
    bytes32[] rs;
    bytes32[] ss;
    bytes32 rawVs;
    uint32 leafCount;
    uint32 leafIndex;
    uint32 channelId;
    uint32 reportFormat;
    bytes32[] proof;
  }

  VerifierProxy internal s_proxy;
  LegacyVerifier internal s_legacyVerifier;
  Verifier internal s_verifier;

  function setUp() public virtual {
    s_proxy = new VerifierProxy(AccessControllerInterface(address(0)));
    s_legacyVerifier = new LegacyVerifier(address(s_proxy));
    s_verifier = new Verifier(address(s_proxy));
    s_proxy.initializeVerifier(address(s_legacyVerifier));
    s_proxy.initializeVerifier(address(s_verifier));

    for (uint8 f = 1; f <= 5; f += 4) {
      address[] memory signers = new address[](3 * f + 1);
      for (uint256 i; i < signers.length; ++i) {
        signers[i] = vm.addr(i + 1);
      }
      Common.AddressAndWeight[] memory noRecipients = new Common.AddressAndWeight[](0);
      s_legacyVerifier.setConfig(_digest("v0.5.1", f), signers, f, noRecipients);
      s_verifier.setConfig(_digest("v0.5.2", f), signers, f, noRecipients);
    }
  }

  function _digest(
    string memory verifier,
    uint8 f
  ) internal pure returns (bytes32) {
    // Real digests start with a two byte prefix. The value does not change gas.
    return keccak256(abi.encode(verifier, f));
  }

  /// @dev A report shaped like a v3 feed report, nine 32 byte words
  function _report(
    uint256 i
  ) internal pure returns (bytes memory) {
    bytes32 feedId = keccak256(abi.encode("feed", i));
    return abi.encode(
      feedId,
      uint32(1_700_000_000),
      uint32(1_700_000_001),
      uint192(1e15),
      uint192(1e16),
      uint32(1_700_086_400),
      int192(2500e18 + int256(i)),
      int192(2499e18),
      int192(2501e18)
    );
  }

  function _legacyPayload(
    bytes32 digest,
    bytes memory report,
    uint256 numSigners
  ) internal pure returns (bytes memory) {
    bytes32[3] memory ctx;
    ctx[0] = digest;
    ctx[1] = bytes32(uint256(5) << 8 | 1); // epoch 5, round 1
    ctx[2] = keccak256("llo extra hash"); // LLO sets a nonzero extra hash
    (bytes32[] memory rs, bytes32[] memory ss, bytes32 rawVs) =
      _sign(keccak256(abi.encodePacked(keccak256(report), ctx)), numSigners);
    return abi.encode(ctx, report, rs, ss, rawVs);
  }

  /// @dev Encodes the payload fields as a flat tuple. abi.encode of a dynamic
  /// struct prefixes the tuple with its offset, so the first word is dropped.
  function _encode(
    MerklePayload memory p
  ) internal pure returns (bytes memory out) {
    bytes memory enc = abi.encode(p);
    assembly {
      out := add(enc, 32)
      mstore(out, sub(mload(enc), 32))
    }
  }

  function _merkleContext(
    bytes32 digest,
    uint64 seqNr
  ) internal pure returns (bytes32[3] memory ctx) {
    ctx[0] = digest;
    ctx[1] = bytes32(MERKLE_TAG) | bytes32(uint256(seqNr));
  }

  function _merkleMessage(
    bytes32 digest,
    uint64 seqNr,
    uint32 leafCount,
    bytes32 root
  ) internal pure returns (bytes32) {
    return keccak256(abi.encodePacked(MERKLE_TAG, digest, seqNr, FAMILY_EVM_MERKLE, leafCount, root));
  }

  function _leafHash(
    uint32 format,
    uint32 channelId,
    bytes memory report
  ) internal pure returns (bytes32) {
    return keccak256(abi.encodePacked(bytes1(0x00), FAMILY_EVM_MERKLE, format, channelId, keccak256(report)));
  }

  /// @dev RFC 9162 tree with promotion of an odd node. Hashes the levels in
  /// place and collects the siblings of leaf index on the way up.
  function _rootAndProof(
    bytes32[] memory leaves,
    uint256 index
  ) internal pure returns (bytes32 root, bytes32[] memory proof) {
    bytes32[] memory level = new bytes32[](leaves.length);
    for (uint256 i; i < leaves.length; ++i) {
      level[i] = leaves[i];
    }
    bytes32[] memory siblings = new bytes32[](32);
    uint256 p;
    for (uint256 n = leaves.length; n > 1; n = (n + 1) / 2) {
      if ((index ^ 1) < n) {
        siblings[p++] = level[index ^ 1];
      }
      for (uint256 i; i < n / 2; ++i) {
        level[i] = keccak256(abi.encodePacked(bytes1(0x01), level[2 * i], level[2 * i + 1]));
      }
      if (n % 2 == 1) {
        level[n / 2] = level[n - 1];
      }
      index /= 2;
    }
    proof = new bytes32[](p);
    for (uint256 i; i < p; ++i) {
      proof[i] = siblings[i];
    }
    return (level[0], proof);
  }

  function _sign(
    bytes32 h,
    uint256 numSigners
  ) internal pure returns (bytes32[] memory rs, bytes32[] memory ss, bytes32 rawVs) {
    rs = new bytes32[](numSigners);
    ss = new bytes32[](numSigners);
    bytes memory vs = new bytes(numSigners);
    for (uint256 i; i < numSigners; ++i) {
      (uint8 v, bytes32 r, bytes32 s) = vm.sign(i + 1, h);
      rs[i] = r;
      ss[i] = s;
      vs[i] = bytes1(v - 27);
    }
    rawVs = bytes32(vs);
  }
}

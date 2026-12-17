// SPDX-License-Identifier: UNLICENSED
pragma solidity 0.8.19;

import {VerifierProxy} from "../../../v0.5.1/VerifierProxy.sol";
import {BaseMerkleVerifierTest} from "../verifier/BaseMerkleVerifierTest.t.sol";
import {console2} from "forge-std/Test.sol";

/// @notice Compares the gas of verifying one report signed alone (legacy)
/// against one leaf of a Merkle bundle signed once at its root.
/// Each test makes one proxy call and logs: execution gas of that call,
/// calldata gas of a transaction carrying it, and payload bytes.
/// Run with --isolate so each call starts with cold accounts and storage:
///   FOUNDRY_PROFILE=llo-feeds forge test --isolate -vv --mc Gas_MerkleVerifier
contract Gas_MerkleVerifierTest is BaseMerkleVerifierTest {
  uint32 internal constant BUNDLE_SIZE = 2000;

  // Legacy payloads through the deployed verifier, the baseline.

  function test_gas_legacy_v051_f1() public {
    _measure("legacy v0.5.1 f=1", _legacyPayload(_digest("v0.5.1", 1), _report(0), 2));
  }

  function test_gas_legacy_v051_f5() public {
    _measure("legacy v0.5.1 f=5", _legacyPayload(_digest("v0.5.1", 5), _report(0), 6));
  }

  // Legacy payloads through the new verifier, to check the legacy path does not regress.

  function test_gas_legacy_v052_f1() public {
    _measure("legacy v0.5.2 f=1", _legacyPayload(_digest("v0.5.2", 1), _report(0), 2));
  }

  function test_gas_legacy_v052_f5() public {
    _measure("legacy v0.5.2 f=5", _legacyPayload(_digest("v0.5.2", 5), _report(0), 6));
  }

  // Merkle payloads. Leaf 0 has the longest proof for each leaf count.

  function test_gas_merkle_5_f1() public {
    _measure("merkle leaves=5 f=1", this.buildMerklePayload(_digest("v0.5.2", 1), 2, 5, 0));
  }

  function test_gas_merkle_64_f1() public {
    _measure("merkle leaves=64 f=1", this.buildMerklePayload(_digest("v0.5.2", 1), 2, 64, 0));
  }

  function test_gas_merkle_512_f1() public {
    _measure("merkle leaves=512 f=1", this.buildMerklePayload(_digest("v0.5.2", 1), 2, 512, 0));
  }

  function test_gas_merkle_2000_f1() public {
    _measure("merkle leaves=2000 f=1", this.buildMerklePayload(_digest("v0.5.2", 1), 2, 2000, 0));
  }

  function test_gas_merkle_16384_f1() public {
    _measure("merkle leaves=16384 f=1", this.buildMerklePayload(_digest("v0.5.2", 1), 2, 16_384, 0));
  }

  function test_gas_merkle_64_f5() public {
    _measure("merkle leaves=64 f=5", this.buildMerklePayload(_digest("v0.5.2", 5), 6, 64, 0));
  }

  function test_gas_merkle_2000_f5() public {
    _measure("merkle leaves=2000 f=5", this.buildMerklePayload(_digest("v0.5.2", 5), 6, 2000, 0));
  }

  // verifyBulk of five reports, the Merkle ones from one bundle.

  function test_gas_bulk5_legacy_v051_f1() public {
    bytes[] memory payloads = new bytes[](5);
    for (uint256 i; i < payloads.length; ++i) {
      payloads[i] = _legacyPayload(_digest("v0.5.1", 1), _report(i), 2);
    }
    _measureBulk("bulk5 legacy v0.5.1 f=1", payloads);
  }

  function test_gas_bulk5_merkle_2000_f1() public {
    bytes[] memory payloads = new bytes[](5);
    for (uint32 i; i < payloads.length; ++i) {
      payloads[i] = this.buildMerklePayload(_digest("v0.5.2", 1), 2, BUNDLE_SIZE, i);
    }
    _measureBulk("bulk5 merkle leaves=2000 f=1", payloads);
  }

  function test_gas_bulk5_legacy_v052_f5() public {
    bytes[] memory payloads = new bytes[](5);
    for (uint256 i; i < payloads.length; ++i) {
      payloads[i] = _legacyPayload(_digest("v0.5.2", 5), _report(i), 6);
    }
    _measureBulk("bulk5 legacy v0.5.2 f=5", payloads);
  }

  function test_gas_bulk5_merkle_64_f5() public {
    bytes[] memory payloads = new bytes[](5);
    for (uint32 i; i < payloads.length; ++i) {
      payloads[i] = this.buildMerklePayload(_digest("v0.5.2", 5), 6, 64, i);
    }
    _measureBulk("bulk5 merkle leaves=64 f=5", payloads);
  }

  /// @dev External, and called through this, so the memory of the tree stays
  /// in its own frame. Otherwise the measured call pays quadratic memory
  /// expansion in the caller for a tree of up to 1 MiB.
  function buildMerklePayload(
    bytes32 digest,
    uint256 numSigners,
    uint32 leafCount,
    uint32 leafIndex
  ) external pure returns (bytes memory) {
    MerklePayload memory p;
    p.report = _report(leafIndex);
    // Only the leaves being verified need real reports, the rest are opaque hashes.
    bytes32[] memory leaves = new bytes32[](leafCount);
    for (uint256 i; i < leafCount; ++i) {
      leaves[i] = keccak256(abi.encode("leaf", i));
    }
    for (uint32 i; i < 5 && i < leafCount; ++i) {
      leaves[i] = _leafHash(FORMAT_EVM_ABI_ENCODE_UNPACKED, CHANNEL_ID + i, _report(i));
    }
    bytes32 root;
    (root, p.proof) = _rootAndProof(leaves, leafIndex);
    p.reportContext = _merkleContext(digest, SEQ_NR);
    (p.rs, p.ss, p.rawVs) = _sign(_merkleMessage(digest, SEQ_NR, leafCount, root), numSigners);
    p.leafCount = leafCount;
    p.leafIndex = leafIndex;
    p.channelId = CHANNEL_ID + leafIndex;
    p.reportFormat = FORMAT_EVM_ABI_ENCODE_UNPACKED;
    return _encode(p);
  }

  function _measure(
    string memory name,
    bytes memory payload
  ) internal {
    s_proxy.verify(payload, "");
    _log(name, abi.encodeCall(VerifierProxy.verify, (payload, bytes(""))));
  }

  function _measureBulk(
    string memory name,
    bytes[] memory payloads
  ) internal {
    s_proxy.verifyBulk(payloads, "");
    _log(name, abi.encodeCall(VerifierProxy.verifyBulk, (payloads, bytes(""))));
  }

  /// @dev Logs: tx gas of the last call, its calldata gas, execution gas
  /// (tx gas less 21000 and calldata) and tx data bytes. Under --isolate
  /// the call is charged as its own transaction.
  function _log(
    string memory name,
    bytes memory txData
  ) internal view {
    uint256 total = vm.lastCallGas().gasTotalUsed;
    uint256 calldataGas = _calldataGas(txData);
    console2.log(name);
    console2.log("  tx, calldata, execution, bytes", total, calldataGas);
    console2.log("                                ", total - 21_000 - calldataGas, txData.length);
  }

  /// @dev EIP-2028 calldata cost: 4 gas per zero byte, 16 per nonzero byte
  function _calldataGas(
    bytes memory data
  ) internal pure returns (uint256 cost) {
    for (uint256 i; i < data.length; ++i) {
      cost += data[i] == 0 ? 4 : 16;
    }
  }
}

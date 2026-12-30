// SPDX-License-Identifier: MIT
pragma solidity >=0.8.0 <0.10.0;

interface ITypeAndVersion {
  function typeAndVersion() external pure returns (string memory);
}
